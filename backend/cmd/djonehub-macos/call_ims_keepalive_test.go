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
	mu              sync.Mutex
	commands        []string
	clccResp        string
	imsCfgResp      string
	volteCfgResp    string
	cemodeResp      string
	cemodeWriteResp string
	cvmodResp       string
	cvmodWriteResp  string
	sdResp          string
	sdWriteResp     string
	cimiResp        string
	copsResp        string
	cregResp        string
	cgsnResp        string
	atiResp         string
	usbcfgResp      string
	ceregResp       string
	cgdcontResp     string
	cgactResp       string
	qimsAct0Resp    string
	qimsAct1Resp    string
	qimsQuerySeq    []string
	qimsQueryIdx    int
	cgact0Resp      string
	cgact1Resp      string
	onCommand       func(cmd string)
}

func newHealthyKeepaliveAT() *keepaliveTestAT {
	return &keepaliveTestAT{
		clccResp:        "OK",
		imsCfgResp:      "+QCFG: \"ims\",1,1\r\nOK",
		volteCfgResp:    "+QCFG: \"volte/disable\",0\r\nOK",
		cemodeResp:      "OK",
		cemodeWriteResp: "OK",
		cvmodResp:       "OK",
		cvmodWriteResp:  "OK",
		sdResp:          "OK",
		sdWriteResp:     "OK",
		cimiResp:        "460151057900591\r\nOK",
		copsResp:        "+COPS: 0,2,\"46015\",7\r\nOK",
		cregResp:        "+CREG: 0,0\r\nOK",
		cgsnResp:        "866069053120521\r\nOK",
		atiResp:         "Baiwang\r\nQDC507\r\nRevision: QDC507GLEFM21\r\nOK",
		usbcfgResp:      "+QCFG: \"usbcfg\",0x2CA3,0x4006,1,1,1,1,1,1,1\r\nOK",
		ceregResp:       "+CEREG: 0,1\r\nOK",
		cgdcontResp:     "+CGDCONT: 1,\"IPV4V6\",\"\"\r\n+CGDCONT: 2,\"IPV4V6\",\"ims\"\r\n+CGDCONT: 3,\"IPV4V6\",\"SOS\"\r\nOK",
		cgactResp:       "+CGACT: 1,1\r\n+CGACT: 2,1\r\n+CGACT: 3,0\r\nOK",
		qimsAct0Resp:    "OK",
		qimsAct1Resp:    "OK",
		qimsQuerySeq:    []string{"+QIMSACT: 1,1\r\nOK"},
		cgact0Resp:      "OK",
		cgact1Resp:      "OK",
	}
}

func (f *keepaliveTestAT) exec(cmd string, _ time.Duration) (string, error) {
	f.mu.Lock()
	f.commands = append(f.commands, cmd)
	hook := f.onCommand
	var resp string
	switch {
	case cmd == "AT+CLCC":
		resp = f.clccResp
	case cmd == `AT+QCFG="ims"`:
		resp = f.imsCfgResp
	case cmd == `AT+QCFG="volte_disable"`:
		resp = f.volteCfgResp
	case cmd == "AT+CEMODE?":
		resp = f.cemodeResp
	case strings.HasPrefix(cmd, "AT+CEMODE="):
		resp = f.cemodeWriteResp
		if !callModeATResponseIsError(resp) {
			f.cemodeResp = "+CEMODE: " + strings.TrimPrefix(cmd, "AT+CEMODE=") + "\r\nOK"
		}
	case cmd == "AT+CVMOD?":
		resp = f.cvmodResp
	case strings.HasPrefix(cmd, "AT+CVMOD="):
		resp = f.cvmodWriteResp
		if !callModeATResponseIsError(resp) {
			f.cvmodResp = "+CVMOD: " + strings.TrimPrefix(cmd, "AT+CVMOD=") + "\r\nOK"
		}
	case cmd == `AT+QCFG="servicedomain"`:
		resp = f.sdResp
	case strings.HasPrefix(cmd, `AT+QCFG="servicedomain",`):
		resp = f.sdWriteResp
		if !callModeATResponseIsError(resp) {
			rest := strings.TrimPrefix(cmd, `AT+QCFG="servicedomain",`)
			val := strings.Split(rest, ",")[0]
			f.sdResp = `+QCFG: "servicedomain",` + val + "\r\nOK"
		}
	case cmd == "AT+CIMI":
		resp = f.cimiResp
	case cmd == "AT+COPS?":
		resp = f.copsResp
	case cmd == "AT+CREG?":
		resp = f.cregResp
	case cmd == "AT+CGSN":
		resp = f.cgsnResp
	case cmd == "ATI":
		resp = f.atiResp
	case cmd == `AT+QCFG="USBCFG"`:
		resp = f.usbcfgResp
	case cmd == "AT+CEREG?":
		resp = f.ceregResp
	case cmd == "AT+CGDCONT?":
		resp = f.cgdcontResp
	case cmd == "AT+CGACT?":
		resp = f.cgactResp
	case cmd == "AT+QIMSACT=0":
		resp = f.qimsAct0Resp
	case cmd == "AT+QIMSACT=1":
		resp = f.qimsAct1Resp
	case cmd == "AT+QIMSACT?":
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
	case cmd == "AT+CGACT=0,2":
		resp = f.cgact0Resp
	case cmd == "AT+CGACT=1,2":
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
		dataDir:                   t.TempDir(),
		atCommandHook:             fake.exec,
		usbDiscoverHook:           func() *usbDeviceStatus { return &usbDeviceStatus{EnumerationID: "enum-1"} },
		callLog:                   newCallLog(filepath.Join(t.TempDir(), "calls.json")),
		imsKeepaliveNow:           nowFn,
		imsRecoveryCooldown:       5 * time.Minute,
		imsUnhealthyConfirmDelay:  5 * time.Millisecond,
		imsKeepaliveToggleDelay:   5 * time.Millisecond,
		imsKeepaliveVerifyTimeout: 60 * time.Millisecond,
		imsKeepaliveVerifyStep:    5 * time.Millisecond,
		imsRadioReattachDelay:     5 * time.Millisecond,
	}
}

func TestIMSHealthWatchdogNeverTearsDownHealthyIMS(t *testing.T) {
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

	// 即使静置超过 2 小时，只要 IMS 健康（+QIMSACT: 1,1 且 IMS PDP 激活），
	// 绝不允许发送 AT+QIMSACT=0 / AT+CGACT=0 / AT+QPING / AT+QCFG="ims",*。
	for _, step := range []time.Duration{0, 16 * time.Minute, 45 * time.Minute, 2 * time.Hour} {
		advance(step)
		res := a.runIMSHealthCheckOnce(context.Background(), "watchdog")
		if !res.Checked || !res.Healthy || res.Recovered || res.Action != "healthy" {
			t.Fatalf("healthy IMS check returned %+v", res)
		}
	}
	for _, cmd := range fake.snapshotCommands() {
		upper := strings.ToUpper(cmd)
		if cmd == "AT+QIMSACT=0" || strings.HasPrefix(upper, "AT+CGACT=0") ||
			strings.Contains(upper, "QPING") || strings.HasPrefix(cmd, `AT+QCFG="ims",`) {
			t.Fatalf("healthy IMS triggered destructive or forbidden command %q in %v", cmd, fake.snapshotCommands())
		}
	}
	a.usbATStatusCache.mu.Lock()
	gotIMS, gotCID := a.usbATStatusCache.imsStatus, a.usbATStatusCache.imsCID
	a.usbATStatusCache.mu.Unlock()
	if gotIMS != 1 || gotCID != 2 {
		t.Fatalf("IMS cache = (%d, %d), want (1, 2)", gotIMS, gotCID)
	}
}

func TestIMSHealthWatchdogTransientDipDoesNotTeardown(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	now := func() time.Time { return base }

	fake := newHealthyKeepaliveAT()
	// 首次检查读到瞬态未注册，3s 二次确认窗口内已自愈
	fake.qimsQuerySeq = []string{"+QIMSACT: 1,0\r\nOK", "+QIMSACT: 1,1\r\nOK"}
	a := newKeepaliveTestApp(t, now, fake)

	res := a.runIMSHealthCheckOnce(context.Background(), "watchdog")
	if !res.Checked || !res.Healthy || res.Recovered || res.Action != "healthy" {
		t.Fatalf("transient dip result = %+v, want healthy without recovery", res)
	}
	for _, cmd := range fake.snapshotCommands() {
		if strings.HasPrefix(cmd, "AT+QIMSACT=") || strings.HasPrefix(cmd, "AT+CGACT=") {
			t.Fatalf("transient IMS dip should not tear down IMS: %v", fake.snapshotCommands())
		}
	}
}

func TestIMSHealthWatchdogRecoversConfirmedUnhealthyAndRespectsCooldown(t *testing.T) {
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
	// 首次探测 + 二次确认均为 1,0；恢复后第 1 次轮询仍为 1,0，第 2 次恢复为 1,1
	fake.qimsQuerySeq = []string{
		"+QIMSACT: 1,0\r\nOK",
		"+QIMSACT: 1,0\r\nOK",
		"+QIMSACT: 1,0\r\nOK",
		"+QIMSACT: 1,1\r\nOK",
	}
	a := newKeepaliveTestApp(t, now, fake)

	res := a.runIMSHealthCheckOnce(context.Background(), "watchdog")
	if !res.Checked || !res.Healthy || !res.Recovered || res.Action != "recovered_qimsact" {
		t.Fatalf("confirmed unhealthy check result = %+v, want recovered_qimsact", res)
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
		t.Fatalf("must never write AT+QCFG=\"ims\",* in watchdog: %v", cmds)
	}

	// 冷却窗口（5 分钟）内再次掉线不得重复触发恢复
	advance(2 * time.Minute)
	fake.mu.Lock()
	fake.qimsQuerySeq = []string{"+QIMSACT: 1,0\r\nOK"}
	fake.qimsQueryIdx = 0
	cmdCountBeforeCooldown := len(fake.commands)
	fake.mu.Unlock()

	cooldownRes := a.runIMSHealthCheckOnce(context.Background(), "watchdog")
	if cooldownRes.Action != "cooldown" || cooldownRes.Recovered {
		t.Fatalf("expected cooldown within 5m, got %+v", cooldownRes)
	}
	for _, cmd := range fake.snapshotCommands()[cmdCountBeforeCooldown:] {
		if strings.HasPrefix(cmd, "AT+QIMSACT=") || strings.HasPrefix(cmd, "AT+CGACT=") {
			t.Fatalf("watchdog tore down IMS during cooldown: %v", fake.snapshotCommands()[cmdCountBeforeCooldown:])
		}
	}

	// 超过 5 分钟冷却后允许再次恢复
	advance(4 * time.Minute)
	fake.mu.Lock()
	fake.qimsQuerySeq = []string{"+QIMSACT: 1,0\r\nOK", "+QIMSACT: 1,0\r\nOK", "+QIMSACT: 1,1\r\nOK"}
	fake.qimsQueryIdx = 0
	fake.mu.Unlock()
	res2 := a.runIMSHealthCheckOnce(context.Background(), "watchdog")
	if !res2.Recovered || res2.Action != "recovered_qimsact" {
		t.Fatalf("expected recovery after cooldown elapsed, got %+v", res2)
	}
}

func TestIMSKeepaliveSkipConditions(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	now := func() time.Time { return base }

	newUnhealthyFake := func() *keepaliveTestAT {
		f := newHealthyKeepaliveAT()
		f.qimsQuerySeq = []string{"+QIMSACT: 1,0\r\nOK", "+QIMSACT: 1,0\r\nOK", "+QIMSACT: 1,1\r\nOK"}
		return f
	}

	t.Run("skips when call is active", func(t *testing.T) {
		fake := newUnhealthyFake()
		fake.clccResp = "+CLCC: 1,1,0,0,0,\"+8613800138000\",145\r\nOK"
		a := newKeepaliveTestApp(t, now, fake)
		if res := a.runIMSHealthCheckOnce(context.Background(), "watchdog"); res.Action != "skipped_not_idle" || res.Recovered {
			t.Fatalf("watchdog ran during active call: %+v", res)
		}
		for _, cmd := range fake.snapshotCommands() {
			if strings.HasPrefix(cmd, "AT+QIMSACT=") || strings.HasPrefix(cmd, "AT+CGACT=") {
				t.Fatalf("watchdog toggled IMS during active call: %v", fake.snapshotCommands())
			}
		}
	})

	t.Run("skips during callModeOperation", func(t *testing.T) {
		fake := newUnhealthyFake()
		a := newKeepaliveTestApp(t, now, fake)
		a.callModeOperation = true
		if res := a.runIMSHealthCheckOnce(context.Background(), "watchdog"); res.Action != "skipped_busy" {
			t.Fatalf("watchdog ran during callModeOperation: %+v", res)
		}
	})

	t.Run("skips during active eSIM operation", func(t *testing.T) {
		fake := newUnhealthyFake()
		a := newKeepaliveTestApp(t, now, fake)
		a.beginESIMOperation("switch_profile", "switching", "89861500112210001581")
		if res := a.runIMSHealthCheckOnce(context.Background(), "watchdog"); res.Action != "skipped_busy" {
			t.Fatalf("watchdog ran during active eSIM operation: %+v", res)
		}
	})

	t.Run("skips during ADB settle window", func(t *testing.T) {
		fake := newUnhealthyFake()
		a := newKeepaliveTestApp(t, now, fake)
		a.usbCurrentEnumID = "enum-1"
		a.usbADBSafeAfter = time.Now().Add(30 * time.Second)
		if res := a.runIMSHealthCheckOnce(context.Background(), "watchdog"); res.Action != "skipped_busy" {
			t.Fatalf("watchdog ran during ADB settle window: %+v", res)
		}
	})

	t.Run("skips when VoLTE is disabled", func(t *testing.T) {
		fake := newUnhealthyFake()
		fake.volteCfgResp = "+QCFG: \"volte/disable\",1\r\nOK"
		a := newKeepaliveTestApp(t, now, fake)
		if res := a.runIMSHealthCheckOnce(context.Background(), "watchdog"); res.Action != "skipped_not_ready" {
			t.Fatalf("watchdog ran when VoLTE was disabled: %+v", res)
		}
	})

	t.Run("skips when LTE is not registered", func(t *testing.T) {
		fake := newUnhealthyFake()
		fake.ceregResp = "+CEREG: 0,2\r\nOK"
		a := newKeepaliveTestApp(t, now, fake)
		if res := a.runIMSHealthCheckOnce(context.Background(), "watchdog"); res.Action != "skipped_no_lte" {
			t.Fatalf("watchdog ran when LTE was not registered: %+v", res)
		}
	})

	t.Run("allows LTE roaming registration 5", func(t *testing.T) {
		fake := newUnhealthyFake()
		fake.ceregResp = "+CEREG: 0,5\r\nOK"
		a := newKeepaliveTestApp(t, now, fake)
		if res := a.runIMSHealthCheckOnce(context.Background(), "watchdog"); !res.Recovered {
			t.Fatalf("watchdog should recover when LTE roaming registered (stat=5), got %+v", res)
		}
	})
}

func TestIMSKeepaliveFallbackToIMSCIDOnlyAndNeverCID1(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	now := func() time.Time { return base }

	t.Run("falls back to verified IMS CID 2 when QIMSACT fails and verifies QIMSACT 1,1", func(t *testing.T) {
		fake := newHealthyKeepaliveAT()
		fake.qimsAct0Resp = "ERROR"
		// 首次与二次确认未注册，AT+CGACT=1,2 + AT+QIMSACT=1 后恢复 1,1
		fake.qimsQuerySeq = []string{"+QIMSACT: 1,0\r\nOK", "+QIMSACT: 1,0\r\nOK", "+QIMSACT: 1,1\r\nOK"}
		a := newKeepaliveTestApp(t, now, fake)
		res := a.runIMSHealthCheckOnce(context.Background(), "watchdog")
		if !res.Recovered || res.Action != "recovered_cgact" || !res.Healthy {
			t.Fatalf("expected fallback recovery to succeed, got %+v", res)
		}
		cmds := fake.snapshotCommands()
		var sawDeact2, sawAct2, sawQIMSAct1, sawCID1 bool
		for _, cmd := range cmds {
			switch cmd {
			case "AT+CGACT=0,2":
				sawDeact2 = true
			case "AT+CGACT=1,2":
				sawAct2 = true
			case "AT+QIMSACT=1":
				sawQIMSAct1 = true
			case "AT+CGACT=0,1", "AT+CGACT=1,1":
				sawCID1 = true
			}
		}
		if !sawDeact2 || !sawAct2 || !sawQIMSAct1 {
			t.Fatalf("expected AT+CGACT=0,2, AT+CGACT=1,2, AT+QIMSACT=1 fallback, got %v", cmds)
		}
		if sawCID1 {
			t.Fatalf("must NEVER touch CID 1: %v", cmds)
		}
	})

	t.Run("fallback does NOT report healthy when PDP active but QIMSACT stays 1,0", func(t *testing.T) {
		fake := newHealthyKeepaliveAT()
		fake.qimsAct0Resp = "ERROR"
		fake.qimsQuerySeq = []string{"+QIMSACT: 1,0\r\nOK"}
		a := newKeepaliveTestApp(t, now, fake)
		res := a.runIMSHealthCheckOnce(context.Background(), "watchdog")
		if res.Recovered || res.Healthy || res.Action != "recovery_failed" {
			t.Fatalf("PDP-only without +QIMSACT: 1,1 must fail recovery, got %+v", res)
		}
		a.usbATStatusCache.mu.Lock()
		gotIMS := a.usbATStatusCache.imsStatus
		a.usbATStatusCache.mu.Unlock()
		if gotIMS != 0 {
			t.Fatalf("IMSStatus cache = %d, want 0 when +QIMSACT stays 1,0", gotIMS)
		}
	})

	t.Run("refuses fallback when no IMS APN exists on CID > 1", func(t *testing.T) {
		fake := newHealthyKeepaliveAT()
		fake.qimsAct0Resp = "ERROR"
		fake.qimsQuerySeq = []string{"+QIMSACT: 1,0\r\nOK"}
		// 即使 CID 1 误配成 "ims"，也绝不能关闭 CID 1
		fake.cgdcontResp = "+CGDCONT: 1,\"IPV4V6\",\"ims\"\r\n+CGDCONT: 2,\"IPV4V6\",\"cbnet\"\r\nOK"
		a := newKeepaliveTestApp(t, now, fake)
		res := a.runIMSHealthCheckOnce(context.Background(), "watchdog")
		if res.Recovered {
			t.Fatalf("fallback should not succeed without verified IMS CID > 1: %+v", res)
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
	fake.qimsQuerySeq = []string{"+QIMSACT: 1,0\r\nOK", "+QIMSACT: 1,0\r\nOK", "+QIMSACT: 1,1\r\nOK"}
	fake.onCommand = func(cmd string) {
		if cmd == "AT+QIMSACT=0" {
			cancel()
		}
	}
	a := newKeepaliveTestApp(t, now, fake)
	_ = a.runIMSHealthCheckOnce(ctx, "watchdog")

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
		dataDir:                   t.TempDir(),
		atCommandHook:             fake.exec,
		usbDiscoverHook:           func() *usbDeviceStatus { return &usbDeviceStatus{EnumerationID: "enum-race"} },
		callLog:                   newCallLog(filepath.Join(t.TempDir(), "calls.json")),
		callPollInterval:          5 * time.Millisecond,
		callCacheTTL:              3 * time.Millisecond,
		imsKeepaliveTickInterval:  8 * time.Millisecond,
		imsRecoveryCooldown:       10 * time.Millisecond,
		imsUnhealthyConfirmDelay:  2 * time.Millisecond,
		imsKeepaliveToggleDelay:   2 * time.Millisecond,
		imsKeepaliveVerifyTimeout: 20 * time.Millisecond,
		imsKeepaliveVerifyStep:    2 * time.Millisecond,
		imsRadioReattachDelay:     2 * time.Millisecond,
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
		var sawQIMS0 atomic.Bool
		fake.onCommand = func(cmd string) {
			if cmd == "AT+QIMSACT=0" {
				sawQIMS0.Store(true)
			}
			if cmd == "AT+QIMSACT?" && sawQIMS0.Load() {
				a.handleUSBATURC("RING")
			}
		}

		res := a.runIMSHealthCheckOnce(context.Background(), "watchdog")
		if !res.Recovered {
			t.Fatalf("expected QIMSACT recovery to exit cleanly on RING, got %+v", res)
		}
		for _, cmd := range fake.snapshotCommands() {
			if strings.HasPrefix(cmd, "AT+CGACT=0,") {
				t.Fatalf("must NOT run AT+CGACT teardown when incoming RING arrived: %v", fake.snapshotCommands())
			}
		}
	})

	t.Run("incoming RING during confirm window aborts before QIMSACT=0", func(t *testing.T) {
		fake := newHealthyKeepaliveAT()
		fake.qimsQuerySeq = []string{"+QIMSACT: 1,0\r\nOK"}
		a := newKeepaliveTestApp(t, now, fake)
		fake.onCommand = func(cmd string) {
			if cmd == "AT+QIMSACT?" {
				a.handleUSBATURC("RING")
			}
		}

		res := a.runIMSHealthCheckOnce(context.Background(), "watchdog")
		if res.Action != "skipped_not_idle" {
			t.Fatalf("expected skipped_not_idle on RING during probe, got %+v", res)
		}
		for _, cmd := range fake.snapshotCommands() {
			if strings.HasPrefix(cmd, "AT+QIMSACT=") || strings.HasPrefix(cmd, "AT+CGACT=") {
				t.Fatalf("must NOT tear down IMS after RING URC: %v", fake.snapshotCommands())
			}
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

func TestIMSRecoveryCooldownAndWakeJumpAcrossSleep(t *testing.T) {
	// 模拟 macOS 休眠：单调时间只前进 1 秒，但挂钟前进了 20 分钟
	base := time.Now()
	afterShort := base.Add(time.Second)
	wallLater := base.Round(0).Add(20 * time.Minute)

	a := &app{
		imsRecoveryCooldown: 5 * time.Minute,
		lastIMSRecoveryAt:   base,
	}
	if !a.imsRecoveryInCooldown(afterShort) {
		t.Fatal("should still be in cooldown after 1 second")
	}
	if a.imsRecoveryInCooldown(wallLater) {
		t.Fatal("cooldown should expire when wall clock advanced 20 minutes across sleep")
	}
	if imsWakeJumpDetected(base, base.Add(2*time.Minute), 2*time.Minute) {
		t.Fatal("normal 2-minute tick should not trigger wake jump")
	}
	if !imsWakeJumpDetected(base, wallLater, 2*time.Minute) {
		t.Fatal("20-minute wall clock jump across sleep must be detected")
	}
}

func TestIMSHealthWatchdogOneTimeNASAlignmentAndBackupSafety(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	now := func() time.Time { return base }

	fake := newHealthyKeepaliveAT()
	// 模拟实机 QDC507GLEFM21 + 中国广电 46015 基线状态：CEMODE 只读返回 +CME ERROR: 4，CVMOD=3，servicedomain=2，CREG=0,3
	fake.cemodeResp = "+CEMODE: 2\r\nOK"
	fake.cemodeWriteResp = "+CME ERROR: 4"
	fake.cvmodResp = "+CVMOD: 3\r\nOK"
	fake.sdResp = `+QCFG: "servicedomain",2` + "\r\nOK"
	fake.cregResp = "+CREG: 0,3\r\nOK"

	a := newKeepaliveTestApp(t, now, fake)

	res1 := a.runIMSHealthCheckOnce(context.Background(), "watchdog")
	if !res1.Checked || !res1.Healthy || res1.Action != "healthy" || !res1.NASAligned {
		t.Fatalf("first check result = %+v, want healthy with NASAligned=true", res1)
	}

	// 必须先为该 IMEI 落盘 SchemaVersion=3 原始基线备份
	backups, err := a.listCallModeUSBBackups()
	if err != nil {
		t.Fatal(err)
	}
	if len(backups) != 1 || !backups[0].Valid || !backups[0].Restorable || backups[0].ModuleIMEI != "866069053120521" {
		t.Fatalf("expected 1 valid baseline backup before NAS write, got %+v", backups)
	}
	payload, _, err := readCallModeBackupFile(a.callModeBackupDirectory(), backups[0].ID)
	if err != nil {
		t.Fatal(err)
	}
	decoded, err := decodeCallModeUSBBackup(payload)
	if err != nil {
		t.Fatal(err)
	}
	if decoded.Voice == nil || decoded.Voice.CEMODE == nil || *decoded.Voice.CEMODE != 2 ||
		decoded.Voice.CVMOD == nil || *decoded.Voice.CVMOD != 3 ||
		decoded.Voice.ServiceDomain == nil || *decoded.Voice.ServiceDomain != 2 {
		t.Fatalf("backup did not capture original NAS baseline: %+v", decoded.Voice)
	}

	// 验证写入了 CVMOD=1、servicedomain=1,1，且执行了非重启 CFUN=0/1 重附着，但未拆断 IMS
	cmds1 := fake.snapshotCommands()
	var sawCVMOD1, sawSD1, sawCFUN0, sawCFUN1, sawQIMS0 bool
	for _, cmd := range cmds1 {
		switch cmd {
		case "AT+CVMOD=1":
			sawCVMOD1 = true
		case `AT+QCFG="servicedomain",1,1`:
			sawSD1 = true
		case "AT+CFUN=0":
			sawCFUN0 = true
		case "AT+CFUN=1":
			sawCFUN1 = true
		case "AT+QIMSACT=0":
			sawQIMS0 = true
		}
	}
	if !sawCVMOD1 || !sawSD1 || !sawCFUN0 || !sawCFUN1 {
		t.Fatalf("expected CVMOD=1, servicedomain=1,1, CFUN=0/1, got %v", cmds1)
	}
	if sawQIMS0 {
		t.Fatalf("healthy IMS must not trigger AT+QIMSACT=0 during NAS alignment: %v", cmds1)
	}

	// 同 (enumID, imsi) 第二次检查不得重复写 NAS 或重复生成备份
	cmdCountBeforeSecond := len(cmds1)
	res2 := a.runIMSHealthCheckOnce(context.Background(), "watchdog")
	if !res2.Healthy || res2.NASAligned {
		t.Fatalf("second check should not re-align NAS: %+v", res2)
	}
	for _, cmd := range fake.snapshotCommands()[cmdCountBeforeSecond:] {
		if strings.HasPrefix(cmd, "AT+CVMOD=") || strings.HasPrefix(cmd, `AT+QCFG="servicedomain",`) || cmd == "AT+CFUN=0" {
			t.Fatalf("second check unexpectedly re-wrote NAS: %v", fake.snapshotCommands()[cmdCountBeforeSecond:])
		}
	}

	// 切换到双域运营商 eSIM（如中国移动 46000）后应自动恢复 CVMOD=3 与 servicedomain=2，保护 SGs 短信
	a.invalidateUSBATSIMStatusCache()
	fake.mu.Lock()
	fake.cimiResp = "460001234567890\r\nOK"
	fake.copsResp = "+COPS: 0,2,\"46000\",7\r\nOK"
	fake.cregResp = "+CREG: 0,1\r\nOK"
	cmdCountBeforeSwitch := len(fake.commands)
	fake.mu.Unlock()

	res3 := a.runIMSHealthCheckOnce(context.Background(), "watchdog")
	if !res3.Healthy || !res3.NASAligned {
		t.Fatalf("expected dual-domain eSIM switch to re-align NAS, got %+v", res3)
	}
	var sawCVMOD3, sawSD2 bool
	for _, cmd := range fake.snapshotCommands()[cmdCountBeforeSwitch:] {
		if cmd == "AT+CVMOD=3" {
			sawCVMOD3 = true
		}
		if cmd == `AT+QCFG="servicedomain",2,1` {
			sawSD2 = true
		}
	}
	if !sawCVMOD3 || !sawSD2 {
		t.Fatalf("expected dual-domain switch to restore CVMOD=3 and servicedomain=2, got %v", fake.snapshotCommands()[cmdCountBeforeSwitch:])
	}
}

func TestCallIMSCheckAPIEndpoint(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	now := func() time.Time { return base }

	fake := newHealthyKeepaliveAT()
	a := newKeepaliveTestApp(t, now, fake)

	// 健康态返回 200 healthy
	rec := httptest.NewRecorder()
	a.routes().ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/api/call/ims/check", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /api/call/ims/check status = %d body = %s", rec.Code, rec.Body.String())
	}
	var res imsHealthCheckResult
	if err := json.Unmarshal(rec.Body.Bytes(), &res); err != nil {
		t.Fatal(err)
	}
	if !res.Checked || !res.Healthy || res.Action != "healthy" || res.IMSCID != 2 {
		t.Fatalf("unexpected healthy API result: %+v", res)
	}

	// 通话中安全跳过
	fake.mu.Lock()
	fake.clccResp = "+CLCC: 1,0,0,0,0,\"10086\",129\r\nOK"
	fake.mu.Unlock()
	recBusy := httptest.NewRecorder()
	a.routes().ServeHTTP(recBusy, httptest.NewRequest(http.MethodPost, "/api/call/ims/check", nil))
	if recBusy.Code != http.StatusOK {
		t.Fatalf("POST /api/call/ims/check during call status = %d", recBusy.Code)
	}
	var busyRes imsHealthCheckResult
	if err := json.Unmarshal(recBusy.Body.Bytes(), &busyRes); err != nil {
		t.Fatal(err)
	}
	if busyRes.Action != "skipped_not_idle" {
		t.Fatalf("expected skipped_not_idle during active call, got %+v", busyRes)
	}
}

func TestIMSProbeCGACTErrorNeverTriggersTeardown(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	now := func() time.Time { return base }

	t.Run("QIMSACT 1,1 with AT+CGACT? ERROR does not treat PDP as inactive", func(t *testing.T) {
		fake := newHealthyKeepaliveAT()
		fake.cgactResp = "ERROR\r\n"
		a := newKeepaliveTestApp(t, now, fake)

		res := a.runIMSHealthCheckOnce(context.Background(), "watchdog")
		if res.Action != "skipped_not_ready" || res.Recovered {
			t.Fatalf("expected skipped_not_ready on CGACT ERROR, got %+v", res)
		}
		for _, cmd := range fake.snapshotCommands() {
			if strings.HasPrefix(cmd, "AT+QIMSACT=") || strings.HasPrefix(cmd, "AT+CGACT=") {
				t.Fatalf("AT+CGACT? ERROR must never trigger teardown: %v", fake.snapshotCommands())
			}
		}
	})

	t.Run("both AT+QIMSACT? and AT+CGACT? returning ERROR does not trigger teardown", func(t *testing.T) {
		fake := newHealthyKeepaliveAT()
		fake.qimsQuerySeq = []string{"ERROR\r\n"}
		fake.cgactResp = "ERROR\r\n"
		a := newKeepaliveTestApp(t, now, fake)

		res := a.runIMSHealthCheckOnce(context.Background(), "watchdog")
		if res.Action != "skipped_not_ready" || res.Recovered {
			t.Fatalf("expected skipped_not_ready when both probes return ERROR, got %+v", res)
		}
		for _, cmd := range fake.snapshotCommands() {
			if strings.HasPrefix(cmd, "AT+QIMSACT=") || strings.HasPrefix(cmd, "AT+CGACT=") {
				t.Fatalf("probe ERRORs must never trigger teardown: %v", fake.snapshotCommands())
			}
		}
	})

	t.Run("isLTERegistered requires +CEREG and ignores +CREG", func(t *testing.T) {
		if isLTERegistered("+CREG: 0,1\r\nOK") {
			t.Fatal("isLTERegistered unexpectedly matched +CREG: 0,1")
		}
		if !isLTERegistered("+CEREG: 0,1\r\nOK") || !isLTERegistered("+CEREG: 2,5,\"1A2B\",\"01234567\",7\r\nOK") {
			t.Fatal("isLTERegistered failed on valid +CEREG responses")
		}
	})
}

func TestIMSHealthWatchdogDoesNotBlockCallControlDuringConfirmDelay(t *testing.T) {
	base := time.Date(2026, 12, 10, 10, 0, 0, 0, time.UTC)
	now := func() time.Time { return base }

	fake := newHealthyKeepaliveAT()
	fake.qimsQuerySeq = []string{"+QIMSACT: 1,0\r\nOK"}
	a := newKeepaliveTestApp(t, now, fake)
	a.imsUnhealthyConfirmDelay = 120 * time.Millisecond

	enteredConfirm := make(chan struct{}, 1)
	fake.onCommand = func(cmd string) {
		if cmd == "AT+CGACT?" {
			select {
			case enteredConfirm <- struct{}{}:
			default:
			}
		}
	}

	resultCh := make(chan imsHealthCheckResult, 1)
	go func() {
		resultCh <- a.runIMSHealthCheckOnce(context.Background(), "watchdog")
	}()

	<-enteredConfirm
	// 等待短暂时间进入 confirmDelay 睡眠，确认 callControlMu 未被持有。
	time.Sleep(15 * time.Millisecond)

	start := time.Now()
	a.handleUSBATURC("RING")
	st := a.currentCallState()
	elapsed := time.Since(start)
	if st.State != "incoming" {
		t.Fatalf("expected incoming call state during confirm window, got %+v", st)
	}
	if elapsed > 60*time.Millisecond {
		t.Fatalf("currentCallState was blocked by confirmDelay (elapsed=%v)", elapsed)
	}

	res := <-resultCh
	if res.Action != "skipped_not_idle" || res.Recovered {
		t.Fatalf("expected watchdog to abort cleanly on incoming RING, got %+v", res)
	}
	if a.imsRecoveryInCooldown(base) {
		t.Fatal("aborted check must NOT consume recovery cooldown")
	}
}
