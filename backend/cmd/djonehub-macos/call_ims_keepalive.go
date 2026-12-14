package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"
)

const (
	defaultCallPollInterval          = 2 * time.Second
	defaultCallStateCacheTTL         = 1200 * time.Millisecond
	defaultIMSKeepaliveTickInterval  = 2 * time.Minute
	defaultIMSRecoveryCooldown       = 5 * time.Minute
	defaultIMSUnhealthyConfirmDelay  = 3 * time.Second
	defaultIMSKeepaliveToggleDelay   = 3 * time.Second
	defaultIMSKeepaliveVerifyTimeout = 15 * time.Second
	defaultIMSKeepaliveVerifyStep    = 500 * time.Millisecond
	defaultIMSRadioReattachDelay     = 2500 * time.Millisecond
	defaultIMSWakeJumpTolerance      = 30 * time.Second
	defaultUSBATSIMInfoCacheTTL      = 60 * time.Second
	defaultUSBATIMSStatusCacheTTL    = 30 * time.Second
)

type imsHealthCheckResult struct {
	Checked    bool   `json:"checked"`
	Healthy    bool   `json:"healthy"`
	Recovered  bool   `json:"recovered"`
	Action     string `json:"action"`
	IMSCID     int    `json:"ims_cid,omitempty"`
	NASAligned bool   `json:"nas_aligned,omitempty"`
	Detail     string `json:"detail,omitempty"`
}

var (
	clipNumberPattern  = regexp.MustCompile(`(?i)\+CLIP:\s*"([^"]*)"`)
	qimsActPattern     = regexp.MustCompile(`(?i)\+QIMSACT:\s*(\d+)(?:\s*,\s*(\d+))?`)
	ceregStatusPattern = regexp.MustCompile(`(?i)\+CEREG:\s*\d+,(\d+)`)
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
	match := ceregStatusPattern.FindStringSubmatch(ceregResp)
	if len(match) != 2 {
		return false
	}
	status, err := strconv.Atoi(match[1])
	return err == nil && (status == 1 || status == 5)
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

	a.imsKeepaliveMu.Lock()
	a.nasAlignedEnumID = ""
	a.nasAlignedIMSI = ""
	a.imsKeepaliveMu.Unlock()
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

	a.imsKeepaliveMu.Lock()
	a.nasAlignedIMSI = ""
	a.imsKeepaliveMu.Unlock()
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

// MARK: - 纯 VoLTE 待机 IMS 只读健康守望与按需自愈

func (a *app) effectiveIMSKeepaliveTickInterval() time.Duration {
	if a.imsKeepaliveTickInterval > 0 {
		return a.imsKeepaliveTickInterval
	}
	return defaultIMSKeepaliveTickInterval
}

func (a *app) effectiveIMSRecoveryCooldown() time.Duration {
	if a.imsRecoveryCooldown > 0 {
		return a.imsRecoveryCooldown
	}
	return defaultIMSRecoveryCooldown
}

func (a *app) effectiveIMSUnhealthyConfirmDelay() time.Duration {
	if a.imsUnhealthyConfirmDelay > 0 {
		return a.imsUnhealthyConfirmDelay
	}
	return defaultIMSUnhealthyConfirmDelay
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

func (a *app) effectiveIMSRadioReattachDelay() time.Duration {
	if a.imsRadioReattachDelay > 0 {
		return a.imsRadioReattachDelay
	}
	return defaultIMSRadioReattachDelay
}

func (a *app) recordCallActivity() {
	now := a.currentTime()
	a.imsKeepaliveMu.Lock()
	if now.After(a.lastCallActivityAt) {
		a.lastCallActivityAt = now
	}
	a.imsKeepaliveMu.Unlock()
}

func (a *app) recordIMSRecoveryAttempt() {
	now := a.currentTime()
	a.imsKeepaliveMu.Lock()
	a.lastIMSRecoveryAt = now
	a.lastIMSKeepaliveAt = now
	a.imsKeepaliveMu.Unlock()
}

// elapsedWithWakeAwareness 同时比较单调时钟差值与挂钟差值（Round(0) 剥离单调读数），
// 确保 macOS 休眠唤醒后能识别真实经过时长，同时在 NTP 回拨时由单调时钟兜底。
func elapsedWithWakeAwareness(now, ref time.Time) time.Duration {
	if ref.IsZero() {
		return 0
	}
	elapsed := now.Sub(ref)
	if wallElapsed := now.Round(0).Sub(ref.Round(0)); wallElapsed > elapsed {
		elapsed = wallElapsed
	}
	return elapsed
}

func (a *app) imsRecoveryInCooldown(now time.Time) bool {
	cooldown := a.effectiveIMSRecoveryCooldown()
	a.imsKeepaliveMu.Lock()
	ref := a.lastIMSRecoveryAt
	a.imsKeepaliveMu.Unlock()
	if ref.IsZero() {
		return false
	}
	return elapsedWithWakeAwareness(now, ref) < cooldown
}

func imsWakeJumpDetected(lastTick, now time.Time, interval time.Duration) bool {
	if lastTick.IsZero() {
		return false
	}
	wallElapsed := now.Round(0).Sub(lastTick.Round(0))
	return wallElapsed > interval+defaultIMSWakeJumpTolerance
}

// startIMSKeepalive 运行非破坏性只读 IMS 健康守望：
//   - 每 2 分钟只读检查 +QIMSACT? 与 IMS PDP 激活状态，并监测 macOS 休眠唤醒后的挂钟跳变；
//   - IMS 健康时绝不发送 AT+QIMSACT=0 或 AT+CGACT=0，避免无谓拆断 IPsec SA / 更换 IPv6 导致呼入黑洞；
//   - 绝不引入 AT+QPING，绝不周期性写入 AT+QCFG="ims"，也绝不触碰 CID 1 数据承载；
//   - 仅在确认 IMS 真正掉线且满足冷却窗口时，才执行带静默间隔的按需恢复。
func (a *app) startIMSKeepalive(ctx context.Context) {
	a.imsKeepaliveMu.Lock()
	if a.lastCallActivityAt.IsZero() {
		a.lastCallActivityAt = a.currentTime()
	}
	a.imsKeepaliveMu.Unlock()

	interval := a.effectiveIMSKeepaliveTickInterval()
	lastTick := a.currentTime()
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			now := a.currentTime()
			reason := "watchdog"
			if imsWakeJumpDetected(lastTick, now, interval) {
				log.Printf("ims watchdog: wall-clock wake jump detected (%s); running immediate read-only IMS health check",
					now.Round(0).Sub(lastTick.Round(0)))
				reason = "wake_jump"
			}
			lastTick = now
			_ = a.runIMSHealthCheckOnce(ctx, reason)
		}
	}
}

func (a *app) isIMSKeepaliveATAvailable() bool {
	if a.atCommandHook != nil || a.callCommand != nil || a.modem != nil {
		return true
	}
	return a.currentUSBAT() != nil
}

func (a *app) callIMSCheckAPI(w http.ResponseWriter, r *http.Request) {
	result := a.runIMSHealthCheckOnce(r.Context(), "api_check")
	writeJSON(w, http.StatusOK, result)
}

// runIMSKeepaliveOnce 保留兼容入口，执行一次只读 IMS 健康检查与按需恢复，
// 返回 true 表示实际触发并完成了 IMS 恢复。
func (a *app) runIMSKeepaliveOnce(ctx context.Context) bool {
	return a.runIMSHealthCheckOnce(ctx, "watchdog").Recovered
}

// runIMSHealthCheckOnce 执行单次只读 IMS 健康检查，必要时完成一次性语音优先 NAS 对齐，
// 仅在二次确认 IMS 真正失活且未在冷却期时才执行恢复。
func (a *app) runIMSHealthCheckOnce(ctx context.Context, reason string) imsHealthCheckResult {
	if ctx.Err() != nil {
		return imsHealthCheckResult{Action: "skipped_canceled"}
	}
	if a.isCallModeOperationRunning() || isActiveESIMOperation(a.currentESIMOperation()) {
		return imsHealthCheckResult{Action: "skipped_busy"}
	}
	if !a.isIMSKeepaliveATAvailable() {
		return imsHealthCheckResult{Action: "skipped_unavailable"}
	}
	// adbSettleRemaining 与 currentUSBEnumerationID 会检查 USB 枚举，必须在获取 callControlMu 之前执行以遵守锁顺序。
	if a.adbSettleRemaining() > 0 {
		return imsHealthCheckResult{Action: "skipped_busy", Detail: "adb_settle"}
	}
	enumID := a.currentUSBEnumerationID()

	a.callControlMu.Lock()
	if ctx.Err() != nil {
		a.callControlMu.Unlock()
		return imsHealthCheckResult{Action: "skipped_canceled"}
	}
	if a.isCallModeOperationRunning() || isActiveESIMOperation(a.currentESIMOperation()) {
		a.callControlMu.Unlock()
		return imsHealthCheckResult{Action: "skipped_busy"}
	}
	state := a.queryCallState()
	if state.State != "idle" {
		a.callControlMu.Unlock()
		return imsHealthCheckResult{Action: "skipped_not_idle", Detail: state.State}
	}

	voice, err := a.readCallModeVoiceConfiguration()
	if err != nil || !voice.ready() {
		a.callControlMu.Unlock()
		return imsHealthCheckResult{Action: "skipped_not_ready"}
	}
	ceregResp, err := a.runATCommand("AT+CEREG?", 3*time.Second)
	if err != nil || !isLTERegistered(ceregResp) {
		a.callControlMu.Unlock()
		return imsHealthCheckResult{Action: "skipped_no_lte"}
	}

	nasAligned := a.ensureVoiceCentricNASLocked(ctx, enumID, voice)

	healthy, known, imsCID, probeDetail := a.probeIMSHealthLocked()
	if !known {
		a.callControlMu.Unlock()
		return imsHealthCheckResult{
			Checked:    true,
			Healthy:    false,
			Action:     "skipped_not_ready",
			IMSCID:     imsCID,
			NASAligned: nasAligned,
			Detail:     probeDetail,
		}
	}
	if healthy {
		a.setUSBATIMSStatusCache(1, imsCID)
		a.callControlMu.Unlock()
		return imsHealthCheckResult{
			Checked:    true,
			Healthy:    true,
			Action:     "healthy",
			IMSCID:     imsCID,
			NASAligned: nasAligned,
		}
	}

	if _, incoming := a.cachedURCCallState(); incoming {
		a.callControlMu.Unlock()
		return imsHealthCheckResult{
			Checked:    true,
			Healthy:    false,
			Action:     "skipped_not_idle",
			IMSCID:     imsCID,
			NASAligned: nasAligned,
			Detail:     "incoming_urc",
		}
	}
	if a.imsRecoveryInCooldown(a.currentTime()) {
		a.setUSBATIMSStatusCache(0, imsCID)
		a.callControlMu.Unlock()
		return imsHealthCheckResult{
			Checked:    true,
			Healthy:    false,
			Action:     "cooldown",
			IMSCID:     imsCID,
			NASAligned: nasAligned,
			Detail:     probeDetail,
		}
	}
	// 释放 callControlMu 后再等待短静默确认期，避免阻塞来电状态查询、接听、拨号或挂断。
	a.callControlMu.Unlock()

	// 二次确认：等待短静默期后再次只读核验，避免打断瞬时小区切换或模块原生 SIP 续约。
	confirmDelay := a.effectiveIMSUnhealthyConfirmDelay()
	if !sleepKeepaliveCtx(ctx, confirmDelay) {
		return imsHealthCheckResult{
			Checked:    true,
			Healthy:    false,
			Action:     "skipped_canceled",
			IMSCID:     imsCID,
			NASAligned: nasAligned,
		}
	}
	if a.adbSettleRemaining() > 0 {
		return imsHealthCheckResult{
			Checked:    true,
			Healthy:    false,
			Action:     "skipped_busy",
			IMSCID:     imsCID,
			NASAligned: nasAligned,
			Detail:     "adb_settle",
		}
	}

	a.callControlMu.Lock()
	defer a.callControlMu.Unlock()

	if ctx.Err() != nil {
		return imsHealthCheckResult{
			Checked:    true,
			Healthy:    false,
			Action:     "skipped_canceled",
			IMSCID:     imsCID,
			NASAligned: nasAligned,
		}
	}
	if a.isCallModeOperationRunning() || isActiveESIMOperation(a.currentESIMOperation()) {
		return imsHealthCheckResult{
			Checked:    true,
			Healthy:    false,
			Action:     "skipped_busy",
			IMSCID:     imsCID,
			NASAligned: nasAligned,
		}
	}
	if _, incoming := a.cachedURCCallState(); incoming {
		return imsHealthCheckResult{
			Checked:    true,
			Healthy:    false,
			Action:     "skipped_not_idle",
			IMSCID:     imsCID,
			NASAligned: nasAligned,
			Detail:     "incoming_urc",
		}
	}
	if state := a.queryCallState(); state.State != "idle" {
		return imsHealthCheckResult{
			Checked:    true,
			Healthy:    false,
			Action:     "skipped_not_idle",
			IMSCID:     imsCID,
			NASAligned: nasAligned,
			Detail:     state.State,
		}
	}
	ceregConfirm, ceregConfirmErr := a.runATCommand("AT+CEREG?", 3*time.Second)
	if ceregConfirmErr != nil || !isLTERegistered(ceregConfirm) {
		return imsHealthCheckResult{
			Checked:    true,
			Healthy:    false,
			Action:     "skipped_no_lte",
			IMSCID:     imsCID,
			NASAligned: nasAligned,
		}
	}

	confirmHealthy, confirmKnown, confirmCID, confirmDetail := a.probeIMSHealthLocked()
	if confirmCID > 1 {
		imsCID = confirmCID
	}
	if !confirmKnown {
		return imsHealthCheckResult{
			Checked:    true,
			Healthy:    false,
			Action:     "skipped_not_ready",
			IMSCID:     imsCID,
			NASAligned: nasAligned,
			Detail:     confirmDetail,
		}
	}
	if confirmHealthy {
		a.setUSBATIMSStatusCache(1, imsCID)
		log.Printf("ims watchdog (%s): transient IMS dip self-healed during %s confirm window (ims_cid=%d)", reason, confirmDelay, imsCID)
		return imsHealthCheckResult{
			Checked:    true,
			Healthy:    true,
			Action:     "healthy",
			IMSCID:     imsCID,
			NASAligned: nasAligned,
		}
	}
	if _, incoming := a.cachedURCCallState(); incoming {
		return imsHealthCheckResult{
			Checked:    true,
			Healthy:    false,
			Action:     "skipped_not_idle",
			IMSCID:     imsCID,
			NASAligned: nasAligned,
			Detail:     "incoming_urc",
		}
	}
	if a.imsRecoveryInCooldown(a.currentTime()) {
		a.setUSBATIMSStatusCache(0, imsCID)
		return imsHealthCheckResult{
			Checked:    true,
			Healthy:    false,
			Action:     "cooldown",
			IMSCID:     imsCID,
			NASAligned: nasAligned,
			Detail:     confirmDetail,
		}
	}

	log.Printf("ims watchdog (%s): confirmed IMS unhealthy (%s, ims_cid=%d); starting recovery", reason, confirmDetail, imsCID)
	action, imsActive := a.recoverIMSLocked(ctx, imsCID)
	if imsActive {
		a.setUSBATIMSStatusCache(1, imsCID)
		return imsHealthCheckResult{
			Checked:    true,
			Healthy:    true,
			Recovered:  action == "recovered_qimsact" || action == "recovered_cgact",
			Action:     action,
			IMSCID:     imsCID,
			NASAligned: nasAligned,
		}
	}
	if action == "recovery_failed" {
		a.setUSBATIMSStatusCache(0, imsCID)
	}
	return imsHealthCheckResult{
		Checked:    true,
		Healthy:    false,
		Recovered:  false,
		Action:     action,
		IMSCID:     imsCID,
		NASAligned: nasAligned,
		Detail:     confirmDetail,
	}
}

// probeIMSHealthLocked 在持有 callControlMu 下执行纯只读 IMS 注册与承载健康检查。
func (a *app) probeIMSHealthLocked() (healthy bool, known bool, imsCID int, detail string) {
	qimsResp, qimsErr := a.runATCommand("AT+QIMSACT?", 3*time.Second)
	cgdcontResp, cgdcontErr := a.runATCommand("AT+CGDCONT?", 4*time.Second)
	if cgdcontErr == nil && !callModeATResponseIsError(cgdcontResp) {
		imsCID = findIMSPDPCID(cgdcontResp)
	}
	cgactResp, cgactErr := a.runATCommand("AT+CGACT?", 3*time.Second)
	cgactValid := cgactErr == nil && !callModeATResponseIsError(cgactResp)
	pdpActive := imsCID > 1 && cgactValid && hasActivePDPContext(cgactResp, imsCID)

	if qimsErr == nil && !callModeATResponseIsError(qimsResp) {
		if enabled, registered, ok := parseQIMSACT(qimsResp); ok {
			qimsHealthy := enabled == 1 && registered == 1
			if imsCID > 1 {
				if qimsHealthy {
					if !cgactValid {
						return false, false, imsCID, "unable to verify IMS PDP state"
					}
					if pdpActive {
						return true, true, imsCID, ""
					}
					return false, true, imsCID, fmt.Sprintf("qimsact=%d,%d pdp_active=false", enabled, registered)
				}
				return false, true, imsCID, fmt.Sprintf("qimsact=%d,%d pdp_active=%v", enabled, registered, pdpActive)
			}
			if qimsHealthy {
				return true, true, imsCID, ""
			}
			return false, true, imsCID, fmt.Sprintf("qimsact=%d,%d", enabled, registered)
		}
	}
	if imsCID > 1 && cgactValid {
		if pdpActive {
			return true, true, imsCID, ""
		}
		return false, true, imsCID, fmt.Sprintf("ims_cid=%d pdp_active=false", imsCID)
	}
	return false, false, imsCID, "unable to determine IMS status"
}

func (a *app) cachedIMSI() string {
	a.usbATStatusCache.mu.Lock()
	imsi := a.usbATStatusCache.imsi
	a.usbATStatusCache.mu.Unlock()
	return imsi
}

// ensureVoiceCentricNASLocked 针对已处于通话就绪态的模块，按 (enumID, imsi) 维度一次性对齐
// 语音优先 NAS 配置（纯 PS 运营商如 46015 对齐 CVMOD=1 / ServiceDomain=1 / CEMODE=3，双域运营商保持
// CVMOD=3 / ServiceDomain=2 / CEMODE=1）。修改前确保该 IMEI 已有 SchemaVersion=3 保护备份。
func (a *app) ensureVoiceCentricNASLocked(ctx context.Context, enumID string, voice callModeVoiceConfiguration) bool {
	if ctx.Err() != nil {
		return false
	}
	if voice.CEMODE == nil && voice.CVMOD == nil && voice.ServiceDomain == nil {
		return false
	}
	imsi := a.cachedIMSI()
	if imsi == "" {
		if cimiResp, err := a.runATCommand("AT+CIMI", 3*time.Second); err == nil {
			imsi = parseUSBATIMSI(cimiResp)
		}
	}
	if imsi == "" {
		return false
	}

	a.imsKeepaliveMu.Lock()
	alreadyAligned := a.nasAlignedEnumID == enumID && a.nasAlignedIMSI == imsi
	a.imsKeepaliveMu.Unlock()
	if alreadyAligned {
		return false
	}
	if _, incoming := a.cachedURCCallState(); incoming {
		return false
	}

	copsResp, _ := a.runATCommand("AT+COPS?", 3*time.Second)
	cregResp, _ := a.runATCommand("AT+CREG?", 3*time.Second)
	target := desiredVoiceCentricNASModes(imsi, copsResp, cregResp, voice)
	markAligned := func() {
		a.imsKeepaliveMu.Lock()
		a.nasAlignedEnumID = enumID
		a.nasAlignedIMSI = imsi
		a.imsKeepaliveMu.Unlock()
	}
	if voice.sameWritableValues(target) {
		markAligned()
		return false
	}

	identity, err := a.currentCallModeModuleIdentity()
	if err != nil {
		log.Printf("ims watchdog: skipping NAS alignment because module identity is unavailable: %v", err)
		return false
	}
	if !a.hasCallModeBackupForIMEI(identity.IMEI) {
		usbResp, usbErr := a.runATCommand(`AT+QCFG="USBCFG"`, 4*time.Second)
		if usbErr != nil {
			log.Printf("ims watchdog: skipping NAS alignment because USBCFG read failed: %v", usbErr)
			return false
		}
		composition, parseErr := parseUSBComposition(usbResp)
		if parseErr != nil {
			log.Printf("ims watchdog: skipping NAS alignment because USBCFG parse failed: %v", parseErr)
			return false
		}
		backupPath, backupErr := a.saveCallModeUSBBackupWithIdentity(composition, voice, identity, callModeBackupReasonBeforeCallMode)
		if backupErr != nil {
			log.Printf("ims watchdog: skipping NAS alignment because safety backup failed: %v", backupErr)
			return false
		}
		log.Printf("ims watchdog: saved baseline module backup before NAS alignment: %s", backupPath)
	}

	if ctx.Err() != nil {
		return false
	}
	if _, incoming := a.cachedURCCallState(); incoming {
		return false
	}

	cemodeUnsupported, changed, applyErr := a.applyCallModeVoiceConfigurationDetailed(target)
	if applyErr != nil {
		log.Printf("ims watchdog: NAS alignment failed: %v", applyErr)
		return false
	}
	markAligned()
	imsiPrefix := imsi
	if len(imsiPrefix) > 5 {
		imsiPrefix = imsiPrefix[:5]
	}
	log.Printf("ims watchdog: aligned NAS voice/domain settings (plmn=%s, changed=%v, cemode_readonly=%v)",
		imsiPrefix, changed, cemodeUnsupported)

	// 若刚切换为纯 PS 服务域且 +CREG 仍停留于被拒态（3），在无来电 URC 时执行一次不掉 USB 的射频重附着。
	if changed && target.ServiceDomain != nil && *target.ServiceDomain == 1 && ctx.Err() == nil {
		if _, incoming := a.cachedURCCallState(); !incoming {
			if cregAfter, err := a.runATCommand("AT+CREG?", 3*time.Second); err == nil && firstNonZeroRegistration(cregAfter) == 3 {
				a.reattachRadioLocked(ctx)
			}
		}
	}
	return changed
}

// reattachRadioLocked 通过 AT+CFUN=0 -> 2.5s -> AT+CFUN=1 执行不掉 USB 的射频重附着。
// 任何情况下（包括 ctx 取消）都必须发送 AT+CFUN=1 恢复射频。
func (a *app) reattachRadioLocked(ctx context.Context) {
	if _, incoming := a.cachedURCCallState(); incoming {
		return
	}
	resp0, err0 := a.runATCommand("AT+CFUN=0", 8*time.Second)
	if !a.callModeATCommandAccepted(resp0, err0) {
		log.Printf("ims watchdog: AT+CFUN=0 for radio re-attach not accepted: err=%v resp=%q", err0, strings.TrimSpace(resp0))
		return
	}
	sleepKeepalive(a.effectiveIMSRadioReattachDelay())
	resp1, err1 := a.runATCommand("AT+CFUN=1", 8*time.Second)
	if !a.callModeATCommandAccepted(resp1, err1) {
		sleepKeepalive(300 * time.Millisecond)
		resp1, err1 = a.runATCommand("AT+CFUN=1", 8*time.Second)
	}
	if !a.callModeATCommandAccepted(resp1, err1) {
		log.Printf("ims watchdog: AT+CFUN=1 restore after radio re-attach failed: err=%v resp=%q", err1, strings.TrimSpace(resp1))
		return
	}
	verifyTimeout := a.effectiveIMSKeepaliveVerifyTimeout()
	verifyStep := a.effectiveIMSKeepaliveVerifyStep()
	deadline := time.Now().Add(verifyTimeout)
	for {
		if _, incoming := a.cachedURCCallState(); incoming {
			return
		}
		if ceregResp, err := a.runATCommand("AT+CEREG?", 3*time.Second); err == nil && isLTERegistered(ceregResp) {
			if qimsResp, qimsErr := a.runATCommand("AT+QIMSACT?", 3*time.Second); qimsErr == nil {
				if enabled, registered, ok := parseQIMSACT(qimsResp); ok && enabled == 1 && registered == 1 {
					log.Printf("ims watchdog: non-reboot radio re-attach recovered LTE+IMS")
					return
				}
			}
		}
		if ctx.Err() != nil || !time.Now().Before(deadline) {
			return
		}
		wait := min(verifyStep, time.Until(deadline))
		if wait > 0 && !sleepKeepaliveCtx(ctx, wait) {
			return
		}
	}
}

// recoverIMSLocked 必须在持有 callControlMu 下且仅在二次确认 IMS 失活后调用。
// 主路径：AT+QIMSACT=0 -> 等待注销与 3s 静默间隔 -> AT+QIMSACT=1 -> 最多 15s 验证 +QIMSACT: 1,1 与 IMS PDP；
// 回退路径：仅当主路径在 15s 后仍未恢复且存在已确认 APN="ims" 且 CID>1 的承载（绝不触碰 CID 1）且无来电 URC 时，
// 执行 AT+CGACT=0,<cid> -> 3s -> AT+CGACT=1,<cid> -> AT+QIMSACT=1 -> 15s 验证 +QIMSACT: 1,1 与 IMS PDP。
// 任何退出路径（包括 ctx 取消）在释放锁前都必须恢复激活态。
func (a *app) recoverIMSLocked(ctx context.Context, imsCID int) (action string, imsActive bool) {
	toggleDelay := a.effectiveIMSKeepaliveToggleDelay()
	verifyTimeout := a.effectiveIMSKeepaliveVerifyTimeout()
	verifyStep := a.effectiveIMSKeepaliveVerifyStep()

	if ctx.Err() != nil {
		return "skipped_canceled", false
	}
	if _, incoming := a.cachedURCCallState(); incoming {
		return "skipped_not_idle", true
	}
	a.recordIMSRecoveryAttempt()

	// 主路径：AT+QIMSACT=0 -> 3s quiet settle -> AT+QIMSACT=1 -> 15s verify
	resp0, err0 := a.runATCommand("AT+QIMSACT=0", 8*time.Second)
	if a.callModeATCommandAccepted(resp0, err0) {
		sleepKeepalive(toggleDelay)
		resp1, err1 := a.runATCommand("AT+QIMSACT=1", 8*time.Second)
		if !a.callModeATCommandAccepted(resp1, err1) {
			sleepKeepalive(min(300*time.Millisecond, toggleDelay))
			resp1, err1 = a.runATCommand("AT+QIMSACT=1", 8*time.Second)
		}
		if a.callModeATCommandAccepted(resp1, err1) {
			if a.waitIMSRegisteredLocked(ctx, imsCID, verifyTimeout, verifyStep) {
				log.Printf("ims watchdog: recovered IMS registration via AT+QIMSACT=0/1 (ims_cid=%d)", imsCID)
				return "recovered_qimsact", true
			}
			log.Printf("ims watchdog: AT+QIMSACT=0/1 completed but +QIMSACT: 1,1 / IMS PDP recovery was not confirmed within %s", verifyTimeout)
		} else {
			log.Printf("ims watchdog: AT+QIMSACT=1 restore failed: err=%v resp=%q", err1, strings.TrimSpace(resp1))
		}
	} else {
		log.Printf("ims watchdog: AT+QIMSACT=0 not accepted (err=%v resp=%q); checking IMS PDP fallback", err0, strings.TrimSpace(resp0))
	}

	// 回退路径：仅针对 AT+CGDCONT? 明确验证 APN="ims" 且 CID > 1 的承载，绝不触碰 CID 1；
	// 若期间已收到来电 URC，绝不拆断 IMS PDP 承载。
	if imsCID <= 1 || ctx.Err() != nil {
		return "recovery_failed", false
	}
	if _, incoming := a.cachedURCCallState(); incoming {
		log.Printf("ims watchdog: incoming call URC observed; skipping AT+CGACT fallback")
		return "skipped_not_idle", true
	}
	deactCmd := fmt.Sprintf("AT+CGACT=0,%d", imsCID)
	actCmd := fmt.Sprintf("AT+CGACT=1,%d", imsCID)
	deactResp, deactErr := a.runATCommand(deactCmd, 8*time.Second)
	if !a.callModeATCommandAccepted(deactResp, deactErr) {
		log.Printf("ims watchdog: fallback %s not accepted: err=%v resp=%q", deactCmd, deactErr, strings.TrimSpace(deactResp))
		return "recovery_failed", false
	}
	sleepKeepalive(toggleDelay)
	actResp, actErr := a.runATCommand(actCmd, 8*time.Second)
	if !a.callModeATCommandAccepted(actResp, actErr) {
		sleepKeepalive(min(300*time.Millisecond, toggleDelay))
		actResp, actErr = a.runATCommand(actCmd, 8*time.Second)
	}
	if !a.callModeATCommandAccepted(actResp, actErr) {
		log.Printf("ims watchdog: fallback %s restore failed: err=%v resp=%q", actCmd, actErr, strings.TrimSpace(actResp))
		return "recovery_failed", false
	}
	qimsActResp, qimsActErr := a.runATCommand("AT+QIMSACT=1", 8*time.Second)
	if !a.callModeATCommandAccepted(qimsActResp, qimsActErr) {
		sleepKeepalive(min(300*time.Millisecond, toggleDelay))
		_, _ = a.runATCommand("AT+QIMSACT=1", 8*time.Second)
	}
	// 回退后必须同时确认 IMS PDP 激活与 +QIMSACT: 1,1，绝不可仅凭 PDP 激活就误判 IMS 已注册。
	if a.waitIMSRegisteredLocked(ctx, imsCID, verifyTimeout, verifyStep) {
		log.Printf("ims watchdog: recovered IMS via %s/%s + AT+QIMSACT=1", deactCmd, actCmd)
		return "recovered_cgact", true
	}
	log.Printf("ims watchdog: fallback %s did not confirm +QIMSACT: 1,1 and active IMS PDP within %s", actCmd, verifyTimeout)
	return "recovery_failed", false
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
				if cgactErr == nil && !callModeATResponseIsError(cgactResp) && hasActivePDPContext(cgactResp, imsCID) {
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
