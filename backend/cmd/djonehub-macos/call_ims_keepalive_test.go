package main

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

type keepaliveTestAT struct {
	mu           sync.Mutex
	commands     []string
	clccResp     string
	imsCfgResp   string
	volteCfgResp string
	ceregResp    string
	cgdcontResp  string
	cgactResp    string
	qimsAct0Resp string
	qimsAct1Resp string
	qimsQuerySeq []string
	qimsQueryIdx int
	cgact0Resp   string
	cgact1Resp   string
	onCommand    func(cmd string)
}

func newHealthyKeepaliveAT() *keepaliveTestAT {
	return &keepaliveTestAT{
		clccResp:     "OK",
		imsCfgResp:   "+QCFG: \"ims\",1,1\r\nOK",
		volteCfgResp: "+QCFG: \"volte/disable\",0\r\nOK",
		ceregResp:    "+CEREG: 0,1\r\nOK",
		cgdcontResp:  "+CGDCONT: 1,\"IPV4V6\",\"\"\r\n+CGDCONT: 2,\"IPV4V6\",\"ims\"\r\n+CGDCONT: 3,\"IPV4V6\",\"SOS\"\r\nOK",
		cgactResp:    "+CGACT: 1,1\r\n+CGACT: 2,1\r\n+CGACT: 3,0\r\nOK",
		qimsAct0Resp: "OK",
		qimsAct1Resp: "OK",
		qimsQuerySeq: []string{"+QIMSACT: 1,0\r\nOK", "+QIMSACT: 1,1\r\nOK"},
		cgact0Resp:   "OK",
		cgact1Resp:   "OK",
	}
}

func (f *keepaliveTestAT) exec(cmd string, _ time.Duration) (string, error) {
	f.mu.Lock()
	f.commands = append(f.commands, cmd)
	hook := f.onCommand
	var resp string
	switch cmd {
	case "AT+CLCC":
		resp = f.clccResp
	case `AT+QCFG="ims"`:
		resp = f.imsCfgResp
	case `AT+QCFG="volte_disable"`:
		resp = f.volteCfgResp
	case "AT+CEREG?":
		resp = f.ceregResp
	case "AT+CGDCONT?":
		resp = f.cgdcontResp
	case "AT+CGACT?":
		resp = f.cgactResp
	case "AT+QIMSACT=0":
		resp = f.qimsAct0Resp
	case "AT+QIMSACT=1":
		resp = f.qimsAct1Resp
	case "AT+QIMSACT?":
		if len(f.qimsQuerySeq) == 0 {
			resp = "+QIMSACT: 1,1\r\nOK"
		} else {
			idx := f.qimsQueryIdx
			if idx >= len(f.qimsQuerySeq) {
				idx = len(f.qimsQuerySeq) - 1
			}
			f.qimsQueryIdx++
			resp = f.qimsQuerySeq[idx]
		}
	case "AT+CGACT=0,2":
		resp = f.cgact0Resp
	case "AT+CGACT=1,2":
		resp = f.cgact1Resp
	default:
		resp = "OK"
	}
	f.mu.Unlock()
	if hook != nil {
		hook(cmd)
	}
	return resp, nil
}

func (f *keepaliveTestAT) snapshotCommands() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.commands...)
}

func newKeepaliveTestApp(t *testing.T, nowFn func() time.Time, fake *keepaliveTestAT) *app {
	t.Helper()
	return &app{
		atCommandHook:             fake.exec,
		usbDiscoverHook:           func() *usbDeviceStatus { return &usbDeviceStatus{EnumerationID: "enum-1"} },
		callLog:                   newCallLog(filepath.Join(t.TempDir(), "calls.json")),
		imsKeepaliveNow:           nowFn,
		imsKeepaliveIdleThreshold: 15 * time.Minute,
		imsKeepaliveToggleDelay:   5 * time.Millisecond,
		imsKeepaliveVerifyTimeout: 60 * time.Millisecond,
		imsKeepaliveVerifyStep:    5 * time.Millisecond,
	}
}

func TestIMSKeepalivePrimaryQIMSACTAndIdleThreshold(t *testing.T) {
	var nowMu sync.Mutex
	current := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	now := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return current
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		current = current.Add(d)
		nowMu.Unlock()
	}

	fake := newHealthyKeepaliveAT()
	a := newKeepaliveTestApp(t, now, fake)
	a.recordCallActivity()

	// 空闲不足 15 分钟不应触发
	advance(14 * time.Minute)
	if a.runIMSKeepaliveOnce(context.Background()) {
		t.Fatal("keepalive ran before 15-minute idle threshold")
	}
	if cmds := fake.snapshotCommands(); len(cmds) != 0 {
		t.Fatalf("expected no AT commands before idle threshold, got %v", cmds)
	}

	// 空闲达到 15 分钟应触发主路径 AT+QIMSACT=0 -> AT+QIMSACT=1 并等待 +QIMSACT: 1,1
	advance(2 * time.Minute)
	if !a.runIMSKeepaliveOnce(context.Background()) {
		t.Fatal("keepalive did not run after 16 minutes idle")
	}
	cmds := fake.snapshotCommands()
	var sawQIMS0, sawQIMS1, sawCGACT0, sawQCFGWrite bool
	for _, cmd := range cmds {
		switch {
		case cmd == "AT+QIMSACT=0":
			sawQIMS0 = true
		case cmd == "AT+QIMSACT=1":
			sawQIMS1 = true
		case strings.HasPrefix(cmd, "AT+CGACT=0,"):
			sawCGACT0 = true
		case strings.HasPrefix(cmd, `AT+QCFG="ims",`):
			sawQCFGWrite = true
		}
	}
	if !sawQIMS0 || !sawQIMS1 {
		t.Fatalf("expected AT+QIMSACT=0 and AT+QIMSACT=1, got %v", cmds)
	}
	if sawCGACT0 {
		t.Fatalf("unexpected CGACT fallback when QIMSACT succeeded: %v", cmds)
	}
	if sawQCFGWrite {
		t.Fatalf("must never write AT+QCFG=\"ims\",* in keepalive: %v", cmds)
	}

	// 刚刷新后 5 分钟内不得重复触发
	advance(5 * time.Minute)
	if a.runIMSKeepaliveOnce(context.Background()) {
		t.Fatal("keepalive ran again before 15 minutes since last keepalive")
	}
}

func TestIMSKeepaliveSkipConditions(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	now := func() time.Time { return base }

	t.Run("skips when call is active", func(t *testing.T) {
		fake := newHealthyKeepaliveAT()
		fake.clccResp = "+CLCC: 1,1,0,0,0,\"+8613800138000\",145\r\nOK"
		a := newKeepaliveTestApp(t, now, fake)
		a.lastCallActivityAt = base.Add(-20 * time.Minute)
		if a.runIMSKeepaliveOnce(context.Background()) {
			t.Fatal("keepalive ran during active call")
		}
		for _, cmd := range fake.snapshotCommands() {
			if strings.HasPrefix(cmd, "AT+QIMSACT=") || strings.HasPrefix(cmd, "AT+CGACT=") {
				t.Fatalf("keepalive toggled IMS during active call: %v", fake.snapshotCommands())
			}
		}
	})

	t.Run("skips during callModeOperation", func(t *testing.T) {
		fake := newHealthyKeepaliveAT()
		a := newKeepaliveTestApp(t, now, fake)
		a.lastCallActivityAt = base.Add(-20 * time.Minute)
		a.callModeOperation = true
		if a.runIMSKeepaliveOnce(context.Background()) {
			t.Fatal("keepalive ran during callModeOperation")
		}
	})

	t.Run("skips during active eSIM operation", func(t *testing.T) {
		fake := newHealthyKeepaliveAT()
		a := newKeepaliveTestApp(t, now, fake)
		a.lastCallActivityAt = base.Add(-20 * time.Minute)
		a.beginESIMOperation("switch_profile", "switching", "89861500112210001581")
		if a.runIMSKeepaliveOnce(context.Background()) {
			t.Fatal("keepalive ran during active eSIM operation")
		}
	})

	t.Run("skips during ADB settle window", func(t *testing.T) {
		fake := newHealthyKeepaliveAT()
		a := newKeepaliveTestApp(t, now, fake)
		a.lastCallActivityAt = base.Add(-20 * time.Minute)
		a.usbCurrentEnumID = "enum-1"
		a.usbADBSafeAfter = time.Now().Add(30 * time.Second)
		if a.runIMSKeepaliveOnce(context.Background()) {
			t.Fatal("keepalive ran during ADB settle window")
		}
	})

	t.Run("skips when VoLTE is disabled", func(t *testing.T) {
		fake := newHealthyKeepaliveAT()
		fake.volteCfgResp = "+QCFG: \"volte/disable\",1\r\nOK"
		a := newKeepaliveTestApp(t, now, fake)
		a.lastCallActivityAt = base.Add(-20 * time.Minute)
		if a.runIMSKeepaliveOnce(context.Background()) {
			t.Fatal("keepalive ran when VoLTE was disabled")
		}
	})

	t.Run("skips when LTE is not registered", func(t *testing.T) {
		fake := newHealthyKeepaliveAT()
		fake.ceregResp = "+CEREG: 0,2\r\nOK"
		a := newKeepaliveTestApp(t, now, fake)
		a.lastCallActivityAt = base.Add(-20 * time.Minute)
		if a.runIMSKeepaliveOnce(context.Background()) {
			t.Fatal("keepalive ran when LTE was not registered")
		}
	})

	t.Run("allows LTE roaming registration 5", func(t *testing.T) {
		fake := newHealthyKeepaliveAT()
		fake.ceregResp = "+CEREG: 0,5\r\nOK"
		a := newKeepaliveTestApp(t, now, fake)
		a.lastCallActivityAt = base.Add(-20 * time.Minute)
		if !a.runIMSKeepaliveOnce(context.Background()) {
			t.Fatal("keepalive should run when LTE roaming registered (stat=5)")
		}
	})
}

func TestIMSKeepaliveFallbackToIMSCIDOnlyAndNeverCID1(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	now := func() time.Time { return base }

	t.Run("falls back to verified IMS CID 2 when QIMSACT fails", func(t *testing.T) {
		fake := newHealthyKeepaliveAT()
		fake.qimsAct0Resp = "ERROR"
		a := newKeepaliveTestApp(t, now, fake)
		a.lastCallActivityAt = base.Add(-20 * time.Minute)
		if !a.runIMSKeepaliveOnce(context.Background()) {
			t.Fatal("expected fallback keepalive to execute")
		}
		cmds := fake.snapshotCommands()
		var sawDeact2, sawAct2, sawCID1 bool
		for _, cmd := range cmds {
			switch cmd {
			case "AT+CGACT=0,2":
				sawDeact2 = true
			case "AT+CGACT=1,2":
				sawAct2 = true
			case "AT+CGACT=0,1", "AT+CGACT=1,1":
				sawCID1 = true
			}
		}
		if !sawDeact2 || !sawAct2 {
			t.Fatalf("expected AT+CGACT=0,2 and AT+CGACT=1,2 fallback, got %v", cmds)
		}
		if sawCID1 {
			t.Fatalf("must NEVER touch CID 1: %v", cmds)
		}
	})

	t.Run("refuses fallback when no IMS APN exists on CID > 1", func(t *testing.T) {
		fake := newHealthyKeepaliveAT()
		fake.qimsAct0Resp = "ERROR"
		// 即使 CID 1 误配成 "ims"，也绝不能关闭 CID 1
		fake.cgdcontResp = "+CGDCONT: 1,\"IPV4V6\",\"ims\"\r\n+CGDCONT: 2,\"IPV4V6\",\"cbnet\"\r\nOK"
		a := newKeepaliveTestApp(t, now, fake)
		a.lastCallActivityAt = base.Add(-20 * time.Minute)
		if a.runIMSKeepaliveOnce(context.Background()) {
			t.Fatal("fallback should not run without verified IMS CID > 1")
		}
		for _, cmd := range fake.snapshotCommands() {
			if strings.HasPrefix(cmd, "AT+CGACT=0,") {
				t.Fatalf("must never deactivate non-IMS or CID 1 context: %v", fake.snapshotCommands())
			}
		}
	})
}

func TestIMSKeepaliveRestoresActiveStateEvenOnContextCancel(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	now := func() time.Time { return base }

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	fake := newHealthyKeepaliveAT()
	fake.onCommand = func(cmd string) {
		if cmd == "AT+QIMSACT=0" {
			cancel()
		}
	}
	a := newKeepaliveTestApp(t, now, fake)
	a.lastCallActivityAt = base.Add(-20 * time.Minute)
	_ = a.runIMSKeepaliveOnce(ctx)

	sawRestore := false
	for _, cmd := range fake.snapshotCommands() {
		if cmd == "AT+QIMSACT=1" {
			sawRestore = true
		}
	}
	if !sawRestore {
		t.Fatalf("AT+QIMSACT=1 was not sent to restore IMS after cancel: %v", fake.snapshotCommands())
	}
}

func TestURCExtractionAndCallCacheInvalidation(t *testing.T) {
	raw := "AT+CSQ\r\n+CSQ: 31,99\r\n\r\nRING\r\n+CLIP: \"+8613900001234\",145,\"\",0,\"\",0\r\n+CRING: VOICE\r\nOK\r\nNO CARRIER\r\n"
	lines := extractCallURCLines(raw)
	if len(lines) != 4 {
		t.Fatalf("expected 4 URC lines, got %d: %v", len(lines), lines)
	}
	if got := parseCLIPNumber(lines[1]); got != "+8613900001234" {
		t.Fatalf("parseCLIPNumber = %q, want +8613900001234", got)
	}

	var clccCalls atomic.Int32
	current := time.Date(2026, 12, 10, 12, 0, 0, 0, time.UTC)
	var nowMu sync.Mutex
	now := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return current
	}

	a := &app{
		callLog:         newCallLog(filepath.Join(t.TempDir(), "calls.json")),
		imsKeepaliveNow: now,
		callCacheTTL:    1200 * time.Millisecond,
		callCommand: func(command, _ string, _ time.Duration, _ func() error) (string, error) {
			if command == "AT+CLCC" {
				clccCalls.Add(1)
			}
			return "OK", nil
		},
	}

	// 第一次 /api/call/status 命中 AT+CLCC
	rec1 := httptest.NewRecorder()
	a.callStatus(rec1, httptest.NewRequest(http.MethodGet, "/api/call/status", nil))
	if clccCalls.Load() != 1 {
		t.Fatalf("first callStatus CLCC count = %d, want 1", clccCalls.Load())
	}

	// 500ms 内第二次请求复用缓存，不发 AT+CLCC
	nowMu.Lock()
	current = current.Add(500 * time.Millisecond)
	nowMu.Unlock()
	rec2 := httptest.NewRecorder()
	a.callStatus(rec2, httptest.NewRequest(http.MethodGet, "/api/call/status", nil))
	if clccCalls.Load() != 1 {
		t.Fatalf("cached callStatus should not query CLCC again, got %d", clccCalls.Load())
	}

	// 收到 RING + CLIP URC 后立即失效缓存并可见 incoming 状态
	a.handleUSBATURC("RING")
	a.handleUSBATURC(`+CLIP: "+8613900001234",145`)
	rec3 := httptest.NewRecorder()
	a.callStatus(rec3, httptest.NewRequest(http.MethodGet, "/api/call/status", nil))
	if clccCalls.Load() != 2 {
		t.Fatalf("URC should invalidate cache and trigger fresh CLCC, got %d", clccCalls.Load())
	}
	var status callStateInfo
	if err := json.Unmarshal(rec3.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status.State != "incoming" || status.Number != "+8613900001234" {
		t.Fatalf("expected incoming +8613900001234 after URC, got %+v", status)
	}

	// NO CARRIER 清除 URC 状态并失效缓存
	a.handleUSBATURC("NO CARRIER")
	rec4 := httptest.NewRecorder()
	a.callStatus(rec4, httptest.NewRequest(http.MethodGet, "/api/call/status", nil))
	if clccCalls.Load() != 3 {
		t.Fatalf("NO CARRIER should invalidate cache, got %d", clccCalls.Load())
	}
	status = callStateInfo{}
	if err := json.Unmarshal(rec4.Body.Bytes(), &status); err != nil {
		t.Fatal(err)
	}
	if status.State != "idle" {
		t.Fatalf("expected idle after NO CARRIER, got %+v", status)
	}
}

func TestUSBATStatusCachingAndIMSStatus(t *testing.T) {
	var nowMu sync.Mutex
	current := time.Date(2026, 12, 10, 14, 0, 0, 0, time.UTC)
	now := func() time.Time {
		nowMu.Lock()
		defer nowMu.Unlock()
		return current
	}
	advance := func(d time.Duration) {
		nowMu.Lock()
		current = current.Add(d)
		nowMu.Unlock()
	}

	var mu sync.Mutex
	counts := make(map[string]int)
	qimsResp := "+QIMSACT: 1,1\r\nOK"
	usbnetResp := "+QCFG: \"usbnet\",1\r\nOK"
	iccidResp := "+QCCID: 89861500112210001581\r\nOK"

	a := &app{
		imsKeepaliveNow:  now,
		usbCurrentEnumID: "enum-a",
		atCommandHook: func(command string, _ time.Duration) (string, error) {
			mu.Lock()
			counts[command]++
			qims := qimsResp
			usbnet := usbnetResp
			iccid := iccidResp
			mu.Unlock()
			switch command {
			case "ATI":
				return "Baiwang\r\nQDC507\r\nRevision: QDC507GLEFM21\r\nOK", nil
			case "AT+CPIN?":
				return "+CPIN: READY\r\nOK", nil
			case "AT+CSQ":
				return "+CSQ: 31,99\r\nOK", nil
			case "AT+CEREG?":
				return "+CEREG: 0,1\r\nOK", nil
			case "AT+COPS=3,2":
				return "OK", nil
			case "AT+COPS?":
				return "+COPS: 0,2,\"46015\",7\r\nOK", nil
			case "AT+QCCID":
				return iccid, nil
			case "AT+CIMI":
				return "460151057900591\r\nOK", nil
			case "AT+CGSN":
				return "866069053120521\r\nOK", nil
			case "AT+QNWINFO":
				return "+QNWINFO: \"TDD LTE\",\"46015\",\"LTE BAND 39\",38400\r\nOK", nil
			case `AT+QCFG="usbnet"`:
				return usbnet, nil
			case "AT+QIMSACT?":
				return qims, nil
			default:
				return "OK", nil
			}
		},
	}

	// 第 1 次查询：填充全部静态/SIM/IMS 字段
	st1, err := a.usbATStatus()
	if err != nil {
		t.Fatal(err)
	}
	if st1.IMSStatus != 1 || st1.IMEI != "866069053120521" || st1.USBNetMode != 1 || st1.ICCID != "89861500112210001581" {
		t.Fatalf("unexpected first status: %+v", st1)
	}

	// 2 秒后第 2 次查询：静态、SIM、IMS 全部命中缓存
	advance(2 * time.Second)
	st2, err := a.usbATStatus()
	if err != nil {
		t.Fatal(err)
	}
	if st2.IMSStatus != 1 || st2.IMEI != st1.IMEI || st2.ICCID != st1.ICCID {
		t.Fatalf("cached status drifted: %+v", st2)
	}
	mu.Lock()
	if counts["ATI"] != 1 || counts["AT+CGSN"] != 1 || counts["AT+COPS=3,2"] != 1 ||
		counts[`AT+QCFG="usbnet"`] != 1 || counts["AT+QCCID"] != 1 || counts["AT+CIMI"] != 1 || counts["AT+QIMSACT?"] != 1 {
		t.Fatalf("static/SIM/IMS commands were not cached on 2s poll: %v", counts)
	}
	if counts["AT+CPIN?"] != 2 || counts["AT+CSQ"] != 2 || counts["AT+CEREG?"] != 2 {
		t.Fatalf("dynamic commands did not refresh: %v", counts)
	}
	qimsResp = "+QIMSACT: 1,0\r\nOK"
	mu.Unlock()

	// 31 秒后：刷新 IMS（30s TTL），仍缓存 SIM（60s TTL）与静态字段
	advance(31 * time.Second)
	st3, err := a.usbATStatus()
	if err != nil {
		t.Fatal(err)
	}
	if st3.IMSStatus != 0 {
		t.Fatalf("expected refreshed IMSStatus=0 after 30s, got %d", st3.IMSStatus)
	}
	mu.Lock()
	if counts["AT+QIMSACT?"] != 2 || counts["AT+QCCID"] != 1 || counts["ATI"] != 1 {
		t.Fatalf("unexpected 30s refresh counts: %v", counts)
	}
	mu.Unlock()

	// 再过 31 秒（总计 > 60s）：刷新 SIM（QCCID/CIMI）
	advance(31 * time.Second)
	if _, err := a.usbATStatus(); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if counts["AT+QCCID"] != 2 || counts["AT+CIMI"] != 2 || counts["ATI"] != 1 {
		t.Fatalf("unexpected 60s refresh counts: %v", counts)
	}
	usbnetResp = "+QCFG: \"usbnet\",0\r\nOK"
	iccidResp = "+QCCID: 89860099999999999999\r\nOK"
	mu.Unlock()

	// setUSBNetMode 失效 usbnet 缓存；eSIM 切换失效 SIM 缓存
	a.invalidateUSBNetStatusCache()
	a.invalidateUSBATSIMStatusCache()
	st5, err := a.usbATStatus()
	if err != nil {
		t.Fatal(err)
	}
	if st5.USBNetMode != 0 || st5.ICCID != "89860099999999999999" {
		t.Fatalf("invalidation did not refresh usbnet/ICCID: %+v", st5)
	}

	// detach 失效全部缓存
	a.invalidateUSBATStatusCache()
	if _, err := a.usbATStatus(); err != nil {
		t.Fatal(err)
	}
	mu.Lock()
	if counts["ATI"] != 2 || counts["AT+CGSN"] != 2 {
		t.Fatalf("full invalidation did not refresh static fields: %v", counts)
	}
	mu.Unlock()
}

func TestCallPollerAndIMSKeepaliveConcurrentRace(t *testing.T) {
	fake := newHealthyKeepaliveAT()
	a := &app{
		atCommandHook:             fake.exec,
		usbDiscoverHook:           func() *usbDeviceStatus { return &usbDeviceStatus{EnumerationID: "enum-race"} },
		callLog:                   newCallLog(filepath.Join(t.TempDir(), "calls.json")),
		callPollInterval:          5 * time.Millisecond,
		callCacheTTL:              3 * time.Millisecond,
		imsKeepaliveTickInterval:  8 * time.Millisecond,
		imsKeepaliveIdleThreshold: 10 * time.Millisecond,
		imsKeepaliveToggleDelay:   2 * time.Millisecond,
		imsKeepaliveVerifyTimeout: 20 * time.Millisecond,
		imsKeepaliveVerifyStep:    2 * time.Millisecond,
	}

	ctx, cancel := context.WithTimeout(context.Background(), 120*time.Millisecond)
	defer cancel()

	var wg sync.WaitGroup
	wg.Add(4)
	go func() {
		defer wg.Done()
		a.startCallPoller(ctx)
	}()
	go func() {
		defer wg.Done()
		a.startIMSKeepalive(ctx)
	}()
	go func() {
		defer wg.Done()
		for ctx.Err() == nil {
			_ = a.cachedCallState()
			_, _ = a.usbATStatus()
			time.Sleep(3 * time.Millisecond)
		}
	}()
	go func() {
		defer wg.Done()
		for i := 0; i < 6 && ctx.Err() == nil; i++ {
			a.handleUSBATURC("RING")
			a.handleUSBATURC(`+CLIP: "+8613800138000",145`)
			time.Sleep(4 * time.Millisecond)
			a.handleUSBATURC("NO CARRIER")
			time.Sleep(12 * time.Millisecond)
		}
	}()
	wg.Wait()
}

func TestRejectAndAnswerClearIncomingURCState(t *testing.T) {
	t.Run("reject via ATH without NO CARRIER does not resurrect incoming call", func(t *testing.T) {
		clccResp := "OK"
		a := &app{
			callLog: newCallLog(filepath.Join(t.TempDir(), "calls.json")),
			callCommand: func(command, _ string, _ time.Duration, _ func() error) (string, error) {
				switch command {
				case "AT+CLCC":
					return clccResp, nil
				case "ATH":
					return "OK", nil
				default:
					return "OK", nil
				}
			},
		}
		a.handleUSBATURC("RING")
		a.handleUSBATURC(`+CLIP: "+8613900008888",145`)

		hangupRec := httptest.NewRecorder()
		a.callHangup(hangupRec, httptest.NewRequest(http.MethodPost, "/api/call/hangup", nil))
		if hangupRec.Code != http.StatusOK {
			t.Fatalf("callHangup status = %d, body = %s", hangupRec.Code, hangupRec.Body.String())
		}

		// 模块 ATH 返回 OK 后未必发送 NO CARRIER；紧随其后的 /api/call/status 必须为 idle
		statusRec := httptest.NewRecorder()
		a.callStatus(statusRec, httptest.NewRequest(http.MethodGet, "/api/call/status", nil))
		var st callStateInfo
		if err := json.Unmarshal(statusRec.Body.Bytes(), &st); err != nil {
			t.Fatal(err)
		}
		if st.State != "idle" {
			t.Fatalf("after ATH reject without NO CARRIER, state = %q, want idle (%+v)", st.State, st)
		}
		if got := len(a.callLog.snapshot()); got != 1 {
			t.Fatalf("call history count = %d, want 1 (no duplicate missed call)", got)
		}
	})

	t.Run("answer via ATA clears incoming URC so subsequent drop stays idle", func(t *testing.T) {
		dataDir := setupTestVoiceRuntimeDir(t)
		readyStatus := newCallModeStatus("ready", "通话模式已就绪")
		readyStatus.ADBEnabled = true
		readyStatus.UACEnabled = true
		readyStatus.InterfacesReady = true
		readyStatus.VoiceConfigured = true
		readyStatus.RuntimeDownloaded = true

		a := &app{
			dataDir:             dataDir,
			callMode:            readyStatus,
			moduleVoicePrepared: true,
			callLog:             newCallLog(filepath.Join(t.TempDir(), "calls.json")),
			callCommand: func(command, _ string, _ time.Duration, _ func() error) (string, error) {
				switch command {
				case "AT+CLCC":
					return "OK", nil
				case "ATA":
					return "OK", nil
				default:
					return "OK", nil
				}
			},
		}
		a.handleUSBATURC("RING")
		a.handleUSBATURC(`+CLIP: "+8613900009999",145`)

		answerRec := httptest.NewRecorder()
		a.callAnswer(answerRec, httptest.NewRequest(http.MethodPost, "/api/call/answer", nil))
		if answerRec.Code != http.StatusOK {
			t.Fatalf("callAnswer status = %d, body = %s", answerRec.Code, answerRec.Body.String())
		}

		// 接听后若对方立刻挂断且未收到 NO CARRIER，不得回弹为 incoming
		statusRec := httptest.NewRecorder()
		a.callStatus(statusRec, httptest.NewRequest(http.MethodGet, "/api/call/status", nil))
		var st callStateInfo
		if err := json.Unmarshal(statusRec.Body.Bytes(), &st); err != nil {
			t.Fatal(err)
		}
		if st.State != "idle" {
			t.Fatalf("after ATA + empty CLCC, state = %q, want idle (%+v)", st.State, st)
		}
	})

	t.Run("active CLCC clears stale incoming URC", func(t *testing.T) {
		clccResp := "+CLCC: 1,1,0,0,0,\"+8613900007777\",145\r\nOK"
		a := &app{
			callLog: newCallLog(filepath.Join(t.TempDir(), "calls.json")),
			callCommand: func(command, _ string, _ time.Duration, _ func() error) (string, error) {
				if command == "AT+CLCC" {
					return clccResp, nil
				}
				return "OK", nil
			},
		}
		a.handleUSBATURC("RING")
		if st := a.currentCallState(); st.State != "active" {
			t.Fatalf("expected active state, got %+v", st)
		}
		clccResp = "OK"
		a.invalidateCallStateCache()
		if st := a.currentCallState(); st.State != "idle" {
			t.Fatalf("expected idle after active call ended without NO CARRIER, got %+v", st)
		}
	})
}

func TestIMSKeepaliveIncomingURCAbortsFallbackAndUnattemptedPreservesStatus(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	now := func() time.Time { return base }

	t.Run("incoming RING during QIMSACT verify exits immediately without CGACT teardown", func(t *testing.T) {
		fake := newHealthyKeepaliveAT()
		fake.qimsQuerySeq = []string{"+QIMSACT: 1,0\r\nOK"}
		a := newKeepaliveTestApp(t, now, fake)
		a.lastCallActivityAt = base.Add(-20 * time.Minute)
		fake.onCommand = func(cmd string) {
			if cmd == "AT+QIMSACT?" {
				a.handleUSBATURC("RING")
			}
		}

		if !a.runIMSKeepaliveOnce(context.Background()) {
			t.Fatal("expected QIMSACT keepalive to report attempted")
		}
		for _, cmd := range fake.snapshotCommands() {
			if strings.HasPrefix(cmd, "AT+CGACT=0,") {
				t.Fatalf("must NOT run AT+CGACT teardown when incoming RING arrived: %v", fake.snapshotCommands())
			}
		}
	})

	t.Run("unattempted keepalive does not clobber cached IMSStatus", func(t *testing.T) {
		fake := newHealthyKeepaliveAT()
		fake.qimsAct0Resp = "ERROR"
		fake.cgdcontResp = "+CGDCONT: 1,\"IPV4V6\",\"\"\r\nOK"
		a := newKeepaliveTestApp(t, now, fake)
		a.setUSBATIMSStatusCache(1, 2)
		a.lastCallActivityAt = base.Add(-20 * time.Minute)

		if a.runIMSKeepaliveOnce(context.Background()) {
			t.Fatal("expected unattempted keepalive to return false")
		}
		a.usbATStatusCache.mu.Lock()
		gotIMS := a.usbATStatusCache.imsStatus
		a.usbATStatusCache.mu.Unlock()
		if gotIMS != 1 {
			t.Fatalf("unattempted keepalive overwrote cached IMSStatus to %d, want 1", gotIMS)
		}
	})
}

func TestCacheGenerationGuardsConcurrentInvalidation(t *testing.T) {
	t.Run("in-flight usbATStatus cannot overwrite concurrent invalidation", func(t *testing.T) {
		now := func() time.Time { return time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC) }
		var invalidated atomic.Bool
		var a *app
		a = &app{
			imsKeepaliveNow:  now,
			usbCurrentEnumID: "enum-gen",
			atCommandHook: func(command string, _ time.Duration) (string, error) {
				if command == "AT+QNWINFO" && invalidated.CompareAndSwap(false, true) {
					// 模拟状态查询在途时发生 usbnet 变更、eSIM 切换与设备拔出
					a.invalidateUSBNetStatusCache()
					a.invalidateUSBATSIMStatusCache()
					a.invalidateUSBATStatusCache()
				}
				switch command {
				case "ATI":
					return "Baiwang\r\nQDC507\r\nOK", nil
				case "AT+CPIN?":
					return "+CPIN: READY\r\nOK", nil
				case "AT+CGSN":
					return "866069053120521\r\nOK", nil
				case "AT+COPS=3,2":
					return "OK", nil
				case `AT+QCFG="usbnet"`:
					return "+QCFG: \"usbnet\",1\r\nOK", nil
				case "AT+QCCID":
					return "+QCCID: 89861500112210001581\r\nOK", nil
				case "AT+CIMI":
					return "460151057900591\r\nOK", nil
				case "AT+QIMSACT?":
					return "+QIMSACT: 1,1\r\nOK", nil
				default:
					return "OK", nil
				}
			},
		}

		if _, err := a.usbATStatus(); err != nil {
			t.Fatal(err)
		}
		a.usbATStatusCache.mu.Lock()
		defer a.usbATStatusCache.mu.Unlock()
		if a.usbATStatusCache.firmwareLoaded || a.usbATStatusCache.usbnetLoaded || !a.usbATStatusCache.simInfoAt.IsZero() || !a.usbATStatusCache.imsStatusAt.IsZero() {
			t.Fatalf("stale in-flight usbATStatus overwrote invalidated cache: %+v", &a.usbATStatusCache)
		}
	})

	t.Run("in-flight currentCallState cannot overwrite URC invalidation", func(t *testing.T) {
		now := func() time.Time { return time.Date(2026, 12, 10, 15, 0, 0, 0, time.UTC) }
		var a *app
		a = &app{
			callLog:         newCallLog(filepath.Join(t.TempDir(), "calls.json")),
			imsKeepaliveNow: now,
			callCacheTTL:    5 * time.Second,
			callCommand: func(command, _ string, _ time.Duration, _ func() error) (string, error) {
				if command == "AT+CLCC" {
					// 模拟 CLCC 执行期间收到来电 URC 导致缓存失效
					a.invalidateCallStateCache()
				}
				return "OK", nil
			},
		}
		_ = a.currentCallState()
		a.callCacheMu.Lock()
		valid := a.callStateValid
		a.callCacheMu.Unlock()
		if valid {
			t.Fatal("stale currentCallState populated cache despite concurrent invalidation")
		}
	})
}

func TestIMSKeepaliveDueWallClockAcrossSleep(t *testing.T) {
	// 模拟 macOS 休眠：单调时间只前进 1 秒，但挂钟前进了 20 分钟
	base := time.Now()
	afterSleep := base.Add(time.Second)
	// 用 Round(0) 构造仅挂钟前进了 20 分钟的时间点，再校验 imsKeepaliveDue
	wallLater := base.Round(0).Add(20 * time.Minute)

	a := &app{
		imsKeepaliveIdleThreshold: 15 * time.Minute,
		lastCallActivityAt:        base,
	}
	if a.imsKeepaliveDue(afterSleep) {
		t.Fatal("should not be due after 1 second")
	}
	if !a.imsKeepaliveDue(wallLater) {
		t.Fatal("should be due when wall clock advanced 20 minutes across sleep")
	}
}
