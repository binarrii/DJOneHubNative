package main

import (
	"context"
	"fmt"
	"log"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultCallPollInterval          = 2 * time.Second
	defaultCallStateCacheTTL         = 1200 * time.Millisecond
	defaultIMSKeepaliveTickInterval  = 1 * time.Minute
	defaultIMSKeepaliveIdleThreshold = 15 * time.Minute
	defaultIMSKeepaliveToggleDelay   = 1200 * time.Millisecond
	defaultIMSKeepaliveVerifyTimeout = 6 * time.Second
	defaultIMSKeepaliveVerifyStep    = 500 * time.Millisecond
	defaultUSBATSIMInfoCacheTTL      = 60 * time.Second
	defaultUSBATIMSStatusCacheTTL    = 30 * time.Second
)

var (
	clipNumberPattern = regexp.MustCompile(`(?i)\+CLIP:\s*"([^"]*)"`)
	qimsActPattern    = regexp.MustCompile(`(?i)\+QIMSACT:\s*(\d+)(?:\s*,\s*(\d+))?`)
)

// usbATStatusCache 按 USB 枚举周期和 SIM 生命周期分层缓存状态查询结果，
// 降低 2 秒轮询对单 USB AT 通道的占用。
type usbATStatusCache struct {
	mu sync.Mutex

	enumID    string
	fullGen   uint64
	usbnetGen uint64
	simGen    uint64
	imsGen    uint64

	firmwareLoaded bool
	firmware       string
	imeiLoaded     bool
	imei           string
	copsFormatSet  bool
	usbnetLoaded   bool
	usbnetMode     int

	simInsertedLast bool
	simInfoAt       time.Time
	iccid           string
	imsi            string

	imsStatusAt time.Time
	imsStatus   int
	imsCID      int
}

func (a *app) currentTime() time.Time {
	if a.imsKeepaliveNow != nil {
		return a.imsKeepaliveNow()
	}
	return time.Now()
}

// extractCallURCLines 从 USB AT 读取或清空缓冲区的数据中提取呼叫相关 URC 行。
func extractCallURCLines(raw string) []string {
	if strings.TrimSpace(raw) == "" {
		return nil
	}
	var lines []string
	for _, line := range splitATLines(raw) {
		upper := strings.ToUpper(line)
		switch {
		case upper == "RING",
			strings.HasPrefix(upper, "+CRING:"),
			strings.HasPrefix(upper, "+CLIP:"),
			upper == "NO CARRIER":
			lines = append(lines, line)
		}
	}
	return lines
}

func parseCLIPNumber(line string) string {
	match := clipNumberPattern.FindStringSubmatch(line)
	if len(match) != 2 {
		return ""
	}
	return strings.TrimSpace(match[1])
}

// handleUSBATURC 在释放 usbAT.mu 之后调用，避免与底层 USB I/O 锁嵌套。
func (a *app) handleUSBATURC(line string) {
	trimmed := strings.TrimSpace(line)
	if trimmed == "" {
		return
	}
	upper := strings.ToUpper(trimmed)
	switch {
	case upper == "RING" || strings.HasPrefix(upper, "+CRING:"):
		a.onURCRing()
	case strings.HasPrefix(upper, "+CLIP:"):
		if number := parseCLIPNumber(trimmed); number != "" {
			a.onURCClip(number)
		} else {
			a.invalidateCallStateCache()
			a.recordCallActivity()
		}
	case upper == "NO CARRIER":
		a.onURCHangup()
	}
}

// parseQIMSACT 解析 AT+QIMSACT? 响应（例如 "+QIMSACT: 1,1" 或 "+QIMSACT: 1"）。
func parseQIMSACT(resp string) (enabled, registered int, ok bool) {
	for _, line := range splitATLines(resp) {
		match := qimsActPattern.FindStringSubmatch(line)
		if match == nil {
			continue
		}
		first, err := strconv.Atoi(match[1])
		if err != nil {
			continue
		}
		if match[2] == "" {
			return first, first, true
		}
		second, err := strconv.Atoi(match[2])
		if err != nil {
			continue
		}
		return first, second, true
	}
	return 0, 0, false
}

// findIMSPDPCID 从 AT+CGDCONT? 中查找 APN 为 "ims" 的精确 PDP CID。
// 始终排除 CID 1（主数据承载），绝不允许关闭互联网承载。
func findIMSPDPCID(cgdcontResp string) int {
	for _, ctx := range parsePDPContexts(cgdcontResp) {
		if ctx.ID > 1 && strings.EqualFold(strings.TrimSpace(ctx.APN), "ims") {
			return ctx.ID
		}
	}
	return 0
}

func hasActivePDPContext(cgactResp string, cid int) bool {
	if cid <= 0 {
		return false
	}
	for _, activeCID := range parseActivePDPContexts(cgactResp) {
		if activeCID == cid {
			return true
		}
	}
	return false
}

func isLTERegistered(ceregResp string) bool {
	status := firstNonZeroRegistration(ceregResp)
	return status == 1 || status == 5
}

// MARK: - 通话状态后台轮询与短时快照缓存

func (a *app) effectiveCallPollInterval() time.Duration {
	if a.callPollInterval > 0 {
		return a.callPollInterval
	}
	return defaultCallPollInterval
}

func (a *app) effectiveCallCacheTTL() time.Duration {
	if a.callCacheTTL > 0 {
		return a.callCacheTTL
	}
	return defaultCallStateCacheTTL
}

func (a *app) callCacheGeneration() uint64 {
	a.callCacheMu.Lock()
	gen := a.callCacheGen
	a.callCacheMu.Unlock()
	return gen
}

func (a *app) updateCallStateCacheIfCurrent(gen uint64, info callStateInfo) {
	a.callCacheMu.Lock()
	defer a.callCacheMu.Unlock()
	if a.callCacheGen != gen {
		return
	}
	if info.State == "unknown" {
		a.callStateValid = false
		return
	}
	a.callStateCached = info
	a.callStateValid = true
	a.callStateAt = a.currentTime()
}

func (a *app) invalidateCallStateCache() {
	a.callCacheMu.Lock()
	a.callCacheGen++
	a.callStateValid = false
	a.callCacheMu.Unlock()
}

// cachedCallState 供 GET /api/call/status 复用后台 2 秒轮询的短时快照（约 1.2 秒），
// 避免前后端同时重复发 AT+CLCC；拨号/接听/挂断/URC 会立即失效缓存。
func (a *app) cachedCallState() callStateInfo {
	ttl := a.effectiveCallCacheTTL()
	now := a.currentTime()
	a.callCacheMu.Lock()
	if a.callStateValid && now.Sub(a.callStateAt) < ttl {
		cached := a.callStateCached
		a.callCacheMu.Unlock()
		return a.withCallSession(cached)
	}
	a.callCacheMu.Unlock()
	return a.currentCallState()
}

func (a *app) startCallPoller(ctx context.Context) {
	interval := a.effectiveCallPollInterval()
	initialDelay := min(interval, time.Second)
	timer := time.NewTimer(initialDelay)
	defer timer.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
			a.pollCallOnce()
			timer.Reset(interval)
		}
	}
}

func (a *app) pollCallOnce() {
	if a.modem != nil {
		return
	}
	if a.isCallModeOperationRunning() || isActiveESIMOperation(a.currentESIMOperation()) {
		return
	}
	if a.atCommandHook == nil && a.callCommand == nil {
		if a.currentUSBAT() == nil {
			if err := a.ensureUSBAT(); err != nil {
				return
			}
		}
	}
	a.currentCallState()
}

// MARK: - USB AT 状态缓存辅助

func (a *app) invalidateUSBATStatusCache() {
	a.usbATStatusCache.mu.Lock()
	a.usbATStatusCache.fullGen++
	a.usbATStatusCache.usbnetGen++
	a.usbATStatusCache.simGen++
	a.usbATStatusCache.imsGen++
	a.usbATStatusCache.enumID = ""
	a.usbATStatusCache.firmwareLoaded = false
	a.usbATStatusCache.firmware = ""
	a.usbATStatusCache.imeiLoaded = false
	a.usbATStatusCache.imei = ""
	a.usbATStatusCache.copsFormatSet = false
	a.usbATStatusCache.usbnetLoaded = false
	a.usbATStatusCache.usbnetMode = -1
	a.usbATStatusCache.simInsertedLast = false
	a.usbATStatusCache.simInfoAt = time.Time{}
	a.usbATStatusCache.iccid = ""
	a.usbATStatusCache.imsi = ""
	a.usbATStatusCache.imsStatusAt = time.Time{}
	a.usbATStatusCache.imsStatus = 0
	a.usbATStatusCache.imsCID = 0
	a.usbATStatusCache.mu.Unlock()
}

func (a *app) invalidateUSBNetStatusCache() {
	a.usbATStatusCache.mu.Lock()
	a.usbATStatusCache.usbnetGen++
	a.usbATStatusCache.usbnetLoaded = false
	a.usbATStatusCache.usbnetMode = -1
	a.usbATStatusCache.mu.Unlock()
}

func (a *app) invalidateUSBATSIMStatusCache() {
	a.usbATStatusCache.mu.Lock()
	a.usbATStatusCache.simGen++
	a.usbATStatusCache.imsGen++
	a.usbATStatusCache.simInfoAt = time.Time{}
	a.usbATStatusCache.iccid = ""
	a.usbATStatusCache.imsi = ""
	a.usbATStatusCache.imsStatusAt = time.Time{}
	a.usbATStatusCache.imsStatus = 0
	a.usbATStatusCache.imsCID = 0
	a.usbATStatusCache.mu.Unlock()
}

func (a *app) setUSBATIMSStatusCache(status, imsCID int) {
	a.usbATStatusCache.mu.Lock()
	a.usbATStatusCache.imsGen++
	a.usbATStatusCache.imsStatus = status
	a.usbATStatusCache.imsStatusAt = a.currentTime()
	if imsCID > 1 {
		a.usbATStatusCache.imsCID = imsCID
	}
	a.usbATStatusCache.mu.Unlock()
}

func (a *app) queryUSBATIMSStatus(knownCID int) (int, int) {
	resp, err := a.runUSBATStatusCommand("AT+QIMSACT?", 3*time.Second)
	if err == nil && !callModeATResponseIsError(resp) {
		if enabled, registered, ok := parseQIMSACT(resp); ok {
			if enabled == 1 && registered == 1 {
				return 1, knownCID
			}
			return 0, knownCID
		}
	}
	imsCID := knownCID
	if imsCID <= 1 {
		if cgdcontResp, cgdcontErr := a.runUSBATStatusCommand("AT+CGDCONT?", 3*time.Second); cgdcontErr == nil {
			imsCID = findIMSPDPCID(cgdcontResp)
		}
	}
	if imsCID > 1 {
		if cgactResp, cgactErr := a.runUSBATStatusCommand("AT+CGACT?", 3*time.Second); cgactErr == nil {
			if hasActivePDPContext(cgactResp, imsCID) {
				return 1, imsCID
			}
		}
	}
	return 0, imsCID
}

// MARK: - 纯 VoLTE 待机 IMS 保活

func (a *app) effectiveIMSKeepaliveTickInterval() time.Duration {
	if a.imsKeepaliveTickInterval > 0 {
		return a.imsKeepaliveTickInterval
	}
	return defaultIMSKeepaliveTickInterval
}

func (a *app) effectiveIMSKeepaliveIdleThreshold() time.Duration {
	if a.imsKeepaliveIdleThreshold > 0 {
		return a.imsKeepaliveIdleThreshold
	}
	return defaultIMSKeepaliveIdleThreshold
}

func (a *app) effectiveIMSKeepaliveToggleDelay() time.Duration {
	if a.imsKeepaliveToggleDelay > 0 {
		return a.imsKeepaliveToggleDelay
	}
	return defaultIMSKeepaliveToggleDelay
}

func (a *app) effectiveIMSKeepaliveVerifyTimeout() time.Duration {
	if a.imsKeepaliveVerifyTimeout > 0 {
		return a.imsKeepaliveVerifyTimeout
	}
	return defaultIMSKeepaliveVerifyTimeout
}

func (a *app) effectiveIMSKeepaliveVerifyStep() time.Duration {
	if a.imsKeepaliveVerifyStep > 0 {
		return a.imsKeepaliveVerifyStep
	}
	return defaultIMSKeepaliveVerifyStep
}

func (a *app) recordCallActivity() {
	now := a.currentTime()
	a.imsKeepaliveMu.Lock()
	if now.After(a.lastCallActivityAt) {
		a.lastCallActivityAt = now
	}
	a.imsKeepaliveMu.Unlock()
}

func (a *app) recordIMSKeepaliveAttempt() {
	now := a.currentTime()
	a.imsKeepaliveMu.Lock()
	a.lastIMSKeepaliveAt = now
	a.imsKeepaliveMu.Unlock()
}

func (a *app) imsKeepaliveDue(now time.Time) bool {
	threshold := a.effectiveIMSKeepaliveIdleThreshold()
	a.imsKeepaliveMu.Lock()
	ref := a.lastCallActivityAt
	if a.lastIMSKeepaliveAt.After(ref) {
		ref = a.lastIMSKeepaliveAt
	}
	a.imsKeepaliveMu.Unlock()
	if ref.IsZero() {
		return false
	}
	// macOS 休眠期间 Go 单调时钟会暂停，因此同时比较单调差值与挂钟差值（Round(0) 剥离单调读数），
	// 确保系统唤醒后能识别真实经过的待机时长，同时在 NTP 回拨时仍可由单调时钟兜底。
	elapsed := now.Sub(ref)
	if wallElapsed := now.Round(0).Sub(ref.Round(0)); wallElapsed > elapsed {
		elapsed = wallElapsed
	}
	return elapsed >= threshold
}

// startIMSKeepalive 在纯 VoLTE 待机空闲超过 15 分钟时，周期性软刷新 IMS 注册，
// 防止运营商网络侧/模块 IMS SIP 绑定老化导致呼入静默失败。
// 绝不周期性写入 AT+QCFG="ims"（会写 NAND EFS），也绝不触碰 CID 1 数据承载。
func (a *app) startIMSKeepalive(ctx context.Context) {
	a.imsKeepaliveMu.Lock()
	if a.lastCallActivityAt.IsZero() {
		a.lastCallActivityAt = a.currentTime()
	}
	a.imsKeepaliveMu.Unlock()

	ticker := time.NewTicker(a.effectiveIMSKeepaliveTickInterval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			_ = a.runIMSKeepaliveOnce(ctx)
		}
	}
}

func (a *app) isIMSKeepaliveATAvailable() bool {
	if a.atCommandHook != nil || a.callCommand != nil || a.modem != nil {
		return true
	}
	return a.currentUSBAT() != nil
}

// runIMSKeepaliveOnce 执行单次待机 IMS 保活检查与软刷新。
// 返回 true 表示实际执行了 IMS 刷新（无论主路径还是回退路径）。
func (a *app) runIMSKeepaliveOnce(ctx context.Context) bool {
	if ctx.Err() != nil {
		return false
	}
	if a.isCallModeOperationRunning() || isActiveESIMOperation(a.currentESIMOperation()) {
		return false
	}
	if !a.isIMSKeepaliveATAvailable() {
		return false
	}
	if !a.imsKeepaliveDue(a.currentTime()) {
		return false
	}
	// adbSettleRemaining 会检查 USB 枚举，必须在获取 callControlMu 之前执行以遵守锁顺序。
	if a.adbSettleRemaining() > 0 {
		return false
	}

	a.callControlMu.Lock()
	defer a.callControlMu.Unlock()

	if ctx.Err() != nil {
		return false
	}
	if a.isCallModeOperationRunning() || isActiveESIMOperation(a.currentESIMOperation()) {
		return false
	}
	if !a.imsKeepaliveDue(a.currentTime()) {
		return false
	}
	state := a.queryCallState()
	if state.State != "idle" {
		return false
	}

	voice, err := a.readCallModeVoiceConfiguration()
	if err != nil || !voice.ready() {
		return false
	}
	ceregResp, err := a.runATCommand("AT+CEREG?", 3*time.Second)
	if err != nil || !isLTERegistered(ceregResp) {
		return false
	}
	cgdcontResp, cgdcontErr := a.runATCommand("AT+CGDCONT?", 4*time.Second)
	imsCID := 0
	if cgdcontErr == nil {
		imsCID = findIMSPDPCID(cgdcontResp)
	}

	a.recordIMSKeepaliveAttempt()
	refreshed, imsActive := a.refreshIMSLocked(ctx, imsCID)
	if refreshed {
		if imsActive {
			a.setUSBATIMSStatusCache(1, imsCID)
		} else {
			a.setUSBATIMSStatusCache(0, imsCID)
		}
	}
	return refreshed
}

// refreshIMSLocked 必须在持有 callControlMu 下调用。
// 优先使用 AT+QIMSACT=0 -> 1.2s -> AT+QIMSACT=1 并轮询确认恢复到 +QIMSACT: 1,1；
// 若主路径失败或未恢复，仅针对已确认 APN="ims" 且 CID>1 的承载执行 AT+CGACT=0/1 回退。
// 任何退出路径（包括 ctx 取消）在释放锁前都必须先尝试恢复激活态。
func (a *app) refreshIMSLocked(ctx context.Context, imsCID int) (attempted bool, imsActive bool) {
	toggleDelay := a.effectiveIMSKeepaliveToggleDelay()
	verifyTimeout := a.effectiveIMSKeepaliveVerifyTimeout()
	verifyStep := a.effectiveIMSKeepaliveVerifyStep()

	// 主路径：AT+QIMSACT=0 -> toggleDelay -> AT+QIMSACT=1
	if ctx.Err() != nil {
		return false, false
	}
	resp0, err0 := a.runATCommand("AT+QIMSACT=0", 8*time.Second)
	if a.callModeATCommandAccepted(resp0, err0) {
		attempted = true
		sleepKeepalive(toggleDelay)
		resp1, err1 := a.runATCommand("AT+QIMSACT=1", 8*time.Second)
		if !a.callModeATCommandAccepted(resp1, err1) {
			sleepKeepalive(min(300*time.Millisecond, toggleDelay))
			resp1, err1 = a.runATCommand("AT+QIMSACT=1", 8*time.Second)
		}
		if a.callModeATCommandAccepted(resp1, err1) {
			if a.waitIMSRegisteredLocked(ctx, imsCID, verifyTimeout, verifyStep) {
				log.Printf("ims keepalive: refreshed IMS registration via AT+QIMSACT=0/1 (ims_cid=%d)", imsCID)
				return true, true
			}
			log.Printf("ims keepalive: AT+QIMSACT=0/1 completed but +QIMSACT: 1,1 / IMS PDP recovery was not confirmed within %s", verifyTimeout)
		} else {
			log.Printf("ims keepalive: AT+QIMSACT=1 restore failed: err=%v resp=%q", err1, strings.TrimSpace(resp1))
		}
	} else {
		log.Printf("ims keepalive: AT+QIMSACT=0 not accepted (err=%v resp=%q); checking IMS PDP fallback", err0, strings.TrimSpace(resp0))
	}

	// 回退路径：仅针对 AT+CGDCONT? 明确验证 APN="ims" 且 CID > 1 的承载，绝不触碰 CID 1；
	// 若期间已收到来电 URC，绝不拆断 IMS PDP 承载。
	if imsCID <= 1 || ctx.Err() != nil {
		return attempted, false
	}
	if _, incoming := a.cachedURCCallState(); incoming {
		log.Printf("ims keepalive: incoming call URC observed; skipping AT+CGACT fallback")
		return attempted, true
	}
	deactCmd := fmt.Sprintf("AT+CGACT=0,%d", imsCID)
	actCmd := fmt.Sprintf("AT+CGACT=1,%d", imsCID)
	deactResp, deactErr := a.runATCommand(deactCmd, 8*time.Second)
	if !a.callModeATCommandAccepted(deactResp, deactErr) {
		log.Printf("ims keepalive: fallback %s not accepted: err=%v resp=%q", deactCmd, deactErr, strings.TrimSpace(deactResp))
		return attempted, false
	}
	attempted = true
	sleepKeepalive(toggleDelay)
	actResp, actErr := a.runATCommand(actCmd, 8*time.Second)
	if !a.callModeATCommandAccepted(actResp, actErr) {
		sleepKeepalive(min(300*time.Millisecond, toggleDelay))
		actResp, actErr = a.runATCommand(actCmd, 8*time.Second)
	}
	if !a.callModeATCommandAccepted(actResp, actErr) {
		log.Printf("ims keepalive: fallback %s restore failed: err=%v resp=%q", actCmd, actErr, strings.TrimSpace(actResp))
		return true, false
	}
	if a.waitIMSPDPActiveLocked(ctx, imsCID, verifyTimeout, verifyStep) {
		log.Printf("ims keepalive: refreshed IMS PDP via %s/%s", deactCmd, actCmd)
		return true, true
	}
	log.Printf("ims keepalive: fallback %s did not confirm active IMS PDP within %s", actCmd, verifyTimeout)
	return true, false
}

func (a *app) waitIMSRegisteredLocked(ctx context.Context, imsCID int, timeout, step time.Duration) bool {
	if step <= 0 {
		step = defaultIMSKeepaliveVerifyStep
	}
	deadline := time.Now().Add(timeout)
	for {
		if _, incoming := a.cachedURCCallState(); incoming {
			return true
		}
		qimsResp, qimsErr := a.runATCommand("AT+QIMSACT?", 3*time.Second)
		if _, incoming := a.cachedURCCallState(); incoming {
			return true
		}
		if qimsErr == nil && !callModeATResponseIsError(qimsResp) {
			if enabled, registered, ok := parseQIMSACT(qimsResp); ok && enabled == 1 && registered == 1 {
				if imsCID <= 1 {
					return true
				}
				cgactResp, cgactErr := a.runATCommand("AT+CGACT?", 3*time.Second)
				if cgactErr == nil && hasActivePDPContext(cgactResp, imsCID) {
					return true
				}
			}
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			return false
		}
		wait := min(step, time.Until(deadline))
		if wait > 0 && !sleepKeepaliveCtx(ctx, wait) {
			return false
		}
	}
}

func (a *app) waitIMSPDPActiveLocked(ctx context.Context, imsCID int, timeout, step time.Duration) bool {
	if imsCID <= 1 {
		return false
	}
	if step <= 0 {
		step = defaultIMSKeepaliveVerifyStep
	}
	deadline := time.Now().Add(timeout)
	for {
		if _, incoming := a.cachedURCCallState(); incoming {
			return true
		}
		cgactResp, cgactErr := a.runATCommand("AT+CGACT?", 3*time.Second)
		if _, incoming := a.cachedURCCallState(); incoming {
			return true
		}
		if cgactErr == nil && hasActivePDPContext(cgactResp, imsCID) {
			return true
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			return false
		}
		wait := min(step, time.Until(deadline))
		if wait > 0 && !sleepKeepaliveCtx(ctx, wait) {
			return false
		}
	}
}

func sleepKeepalive(d time.Duration) {
	if d <= 0 {
		return
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	<-timer.C
}

func sleepKeepaliveCtx(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	timer := time.NewTimer(d)
	defer timer.Stop()
	select {
	case <-ctx.Done():
		return false
	case <-timer.C:
		return true
	}
}
