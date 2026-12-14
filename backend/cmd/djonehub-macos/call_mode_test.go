package main

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"reflect"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	modemruntime "github.com/iniwex5/vohive/internal/modem"
)

func TestCallModeTargetPreservesIdentityAndUnrelatedFlags(t *testing.T) {
	original, err := parseUSBComposition("AT+QCFG=\"USBCFG\"\r\n+QCFG: \"usbcfg\",0x2CA3,0x4006,1,1,1,1,1,0,1\r\nOK")
	if err != nil {
		t.Fatal(err)
	}
	target, err := original.callModeTarget()
	if err != nil {
		t.Fatal(err)
	}
	if target.VendorID != original.VendorID || target.ProductID != original.ProductID {
		t.Fatalf("identity changed: original=%#v target=%#v", original, target)
	}
	wantFlags := []int{1, 1, 1, 1, 1, 1, 1}
	if !reflect.DeepEqual(target.Flags, wantFlags) {
		t.Fatalf("flags = %v, want %v", target.Flags, wantFlags)
	}
	if !reflect.DeepEqual(original.Flags, []int{1, 1, 1, 1, 1, 0, 1}) {
		t.Fatalf("target mutated original flags: %v", original.Flags)
	}
	if got := target.command(); got != `AT+QCFG="USBCFG",0x2CA3,0x4006,1,1,1,1,1,1,1` {
		t.Fatalf("command = %q", got)
	}
}

func TestCallModeTargetRejectsUnknownComposition(t *testing.T) {
	for _, composition := range []usbComposition{
		{VendorID: 0, ProductID: 0x4006, Flags: []int{1, 1, 1, 1, 1, 0, 1}},
		{VendorID: 0x2ca3, ProductID: 0x10000, Flags: []int{1, 1, 1, 1, 1, 0, 1}},
		{VendorID: 0x2ca3, ProductID: 0x4006, Flags: []int{1, 1, 1}},
		{VendorID: 0x2ca3, ProductID: 0x4006, Flags: []int{1, 1, 1, 1, 1, 2, 1}},
	} {
		if _, err := composition.callModeTarget(); err == nil {
			t.Fatalf("callModeTarget(%#v) unexpectedly succeeded", composition)
		}
	}
}

func TestCallModeVoiceConfigurationParsing(t *testing.T) {
	ims, capability, err := parseCallModeIMSConfiguration("AT+QCFG=\"ims\"\r\n+QCFG: \"ims\",0,1\r\nOK")
	if err != nil || ims != 0 || capability != 1 {
		t.Fatalf("IMS parse = %d,%d err=%v", ims, capability, err)
	}
	disabled, err := parseCallModeVoLTEDisabled("AT+QCFG=\"volte_disable\"\r\n+QCFG: \"volte/disable\",0\r\nOK")
	if err != nil || disabled != 0 {
		t.Fatalf("VoLTE parse = %d err=%v", disabled, err)
	}
	ready := callModeVoiceConfiguration{IMS: 1, VoLTECapability: 1, VoLTEDisabled: 0}
	if !ready.ready() {
		t.Fatal("valid IMS/VoLTE configuration was not ready")
	}
	for _, invalid := range []string{"+QCFG: \"ims\",2,1", "+QCFG: \"ims\",1,9", "ERROR"} {
		if _, _, err := parseCallModeIMSConfiguration(invalid); err == nil {
			t.Fatalf("invalid IMS response accepted: %q", invalid)
		}
	}
}

func TestCallModeATResponseErrorDetectionUsesWholeLines(t *testing.T) {
	for _, response := range []string{"ERROR\r\n", "\r\n+CME ERROR: 50\r\n", "AT+QCFG\r\n+CMS ERROR: 302\r\n"} {
		if !callModeATResponseIsError(response) {
			t.Fatalf("error response not detected: %q", response)
		}
	}
	for _, response := range []string{"OK\r\n", "NO ERROR HERE\r\n", "+QCFG: \"error\",1\r\nOK\r\n"} {
		if callModeATResponseIsError(response) {
			t.Fatalf("non-error response rejected: %q", response)
		}
	}
}

func TestCallModeATResponseSuccessRequiresStandaloneOKAndNoError(t *testing.T) {
	for _, response := range []string{"OK\r\n", "AT+QCFG\r\nOK\r\n", "+QCFG: \"usbcfg\",1\r\nOK"} {
		if !callModeATResponseSucceeded(response) {
			t.Fatalf("successful response rejected: %q", response)
		}
	}
	for _, response := range []string{"", "NO ERROR HERE", "ERROR\r\n", "ERROR\r\nOK\r\n"} {
		if callModeATResponseSucceeded(response) {
			t.Fatalf("unsuccessful response accepted: %q", response)
		}
	}
}

func TestCallModeATAcceptanceMatchesTransportContract(t *testing.T) {
	direct := &app{}
	if !direct.callModeATCommandAccepted("AT+QCFG\r\nOK\r\n", nil) {
		t.Fatal("direct USB terminal OK was rejected")
	}
	if direct.callModeATCommandAccepted("", nil) {
		t.Fatal("direct USB response without terminal OK was accepted")
	}
	managed := &app{modem: &modemruntime.Manager{}}
	if !managed.callModeATCommandAccepted("", nil) {
		t.Fatal("manager success contract was rejected after it stripped terminal OK")
	}
	if managed.callModeATCommandAccepted("ERROR", nil) {
		t.Fatal("manager ERROR response was accepted")
	}
}

func TestLegacyQADBKeyDerivationMatchesPublishedVectors(t *testing.T) {
	vectors := map[string]string{
		"12345678": "0jXKXQwSwMxYoeg",
		"15478726": "n9Qq0s1x4LtgAvt",
		"31711264": "SV3LHz1ynUZZmYU",
	}
	for challenge, expected := range vectors {
		actual, err := legacyQADBUnlockPassword(challenge)
		if err != nil {
			t.Fatalf("legacyQADBUnlockPassword(%q): %v", challenge, err)
		}
		if actual != expected {
			t.Fatalf("legacyQADBUnlockPassword(%q) = %q, want %q", challenge, actual, expected)
		}
	}
}

func TestLegacyQADBKeyChallengeParsingIsConservative(t *testing.T) {
	challenge, err := parseLegacyQADBKeyChallenge("AT+QADBKEY?\r\n+QADBKEY: 12345678\r\nOK")
	if err != nil || challenge != "12345678" {
		t.Fatalf("challenge = %q, err=%v", challenge, err)
	}
	for _, response := range []string{
		"AT+QADBKEY?\r\nERROR\r\n",
		"+QADBKEY: P1KR27_13_27_17\r\nOK\r\n",
		"+QADBKEY: 12345678\r\n",
		"+QADBKEY: 12345678\r\n+QADBKEY: 87654321\r\nOK\r\n",
	} {
		if _, err := parseLegacyQADBKeyChallenge(response); err == nil {
			t.Fatalf("unsupported response accepted: %q", response)
		}
	}
	managedChallenge, err := parseLegacyQADBKeyChallengeResponse("+QADBKEY: 12345678", false)
	if err != nil || managedChallenge != "12345678" {
		t.Fatalf("manager response challenge = %q, err=%v", managedChallenge, err)
	}
	if _, err := legacyQADBUnlockPassword("1234"); err == nil {
		t.Fatal("short QADBKEY challenge unexpectedly accepted")
	}
	if _, err := legacyQADBUnlockPassword("12345678\nAT+CFUN=1,1"); err == nil {
		t.Fatal("multiline QADBKEY challenge unexpectedly accepted")
	}
}

func TestUSBReadBackBeforeRebootAllowsOnlyPendingIntendedFlags(t *testing.T) {
	original := usbComposition{VendorID: 0x2ca3, ProductID: 0x4006, Flags: []int{1, 1, 1, 1, 1, 0, 0}}
	target := usbComposition{VendorID: 0x2ca3, ProductID: 0x4006, Flags: []int{1, 1, 1, 1, 1, 1, 1}}
	for _, actual := range []usbComposition{
		original,
		target,
		{VendorID: 0x2ca3, ProductID: 0x4006, Flags: []int{1, 1, 1, 1, 1, 0, 1}},
	} {
		if err := validateUSBReadBackBeforeReboot(original, target, actual); err != nil {
			t.Fatalf("safe pending read-back rejected: %#v: %v", actual, err)
		}
	}
	unexpectedFlag := usbComposition{VendorID: 0x2ca3, ProductID: 0x4006, Flags: []int{0, 1, 1, 1, 1, 0, 1}}
	if err := validateUSBReadBackBeforeReboot(original, target, unexpectedFlag); err == nil {
		t.Fatal("unexpected unrelated flag change accepted")
	}
	unexpectedIdentity := target
	unexpectedIdentity.ProductID = 0x0125
	if err := validateUSBReadBackBeforeReboot(original, target, unexpectedIdentity); err == nil {
		t.Fatal("unexpected USB identity change accepted")
	}
}

func TestSensitiveATFailureNeverIncludesAuthorizationPassword(t *testing.T) {
	password := "0jXKXQwSwMxYoeg"
	detail := callModeSensitiveATFailureDetail(nil, "AT+QADBKEY=\""+password+"\"\r\nERROR\r\n")
	if strings.Contains(detail, password) {
		t.Fatalf("sensitive password leaked in detail: %q", detail)
	}
	unknownDetail := callModeSensitiveATFailureDetail(fmt.Errorf("命令执行超时"), "")
	if !strings.Contains(unknownDetail, "可能已经接受持久授权") {
		t.Fatalf("ambiguous authorization result was not disclosed: %q", unknownDetail)
	}
}

func TestCallModeFailurePreservesAcceptedAuthorizationDisclosure(t *testing.T) {
	application := &app{dataDir: t.TempDir()}
	application.callMode = newCallModeStatus("enabling_usb", "正在开启接口")
	application.callMode.ADBAuthorizationAccepted = true
	application.failCallMode("模块拒绝新的 USB 配置", "模块返回 ERROR")
	status := application.callModeSnapshot()
	if !status.ADBAuthorizationAccepted || !strings.Contains(status.Detail, "持久授权") {
		t.Fatalf("accepted authorization disclosure lost: %#v", status)
	}
}

func TestModuleVoiceRelayURLsKeepImmutableOriginal(t *testing.T) {
	urls := moduleVoiceURLs("relay", "manifest.json")
	if len(urls) != 2 {
		t.Fatalf("relay URL count = %d", len(urls))
	}
	for _, url := range urls {
		if !strings.Contains(url, moduleVoiceCommit) || !strings.HasSuffix(url, "/manifest.json") {
			t.Fatalf("relay URL is not commit-pinned: %s", url)
		}
	}
	direct := moduleVoiceURLs("github", "manifest.json")
	if len(direct) != 1 || direct[0] != moduleVoiceBaseURL+"manifest.json" {
		t.Fatalf("direct URLs = %v", direct)
	}
}

func TestVerifyModuleVoiceFileChecksHashAndRejectsSymlink(t *testing.T) {
	directory := t.TempDir()
	payload := []byte("voice-runtime-test")
	hash := sha256.Sum256(payload)
	expected := moduleVoiceFile{
		Name:   "component.bin",
		Size:   int64(len(payload)),
		SHA256: fmt.Sprintf("%x", hash[:]),
		Mode:   0o644,
	}
	if err := os.WriteFile(filepath.Join(directory, expected.Name), payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifyModuleVoiceFile(directory, expected); err != nil {
		t.Fatalf("valid file rejected: %v", err)
	}
	if err := os.WriteFile(filepath.Join(directory, expected.Name), []byte("voice-runtime-TEST"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := verifyModuleVoiceFile(directory, expected); err == nil {
		t.Fatal("bad hash unexpectedly accepted")
	}
	if err := os.Remove(filepath.Join(directory, expected.Name)); err != nil {
		t.Fatal(err)
	}
	target := filepath.Join(directory, "target.bin")
	if err := os.WriteFile(target, payload, 0o644); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(target, filepath.Join(directory, expected.Name)); err != nil {
		t.Fatal(err)
	}
	if err := verifyModuleVoiceFile(directory, expected); err == nil {
		t.Fatal("symlink unexpectedly accepted")
	}
}

func TestRuntimeDownloadUsesTemporaryFileAndVerifiesHash(t *testing.T) {
	payload := []byte("downloaded voice runtime")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Length", strconv.Itoa(len(payload)))
		_, _ = w.Write(payload)
	}))
	defer server.Close()
	hash := sha256.Sum256(payload)
	expected := moduleVoiceFile{
		Name:   "helper.bin",
		Size:   int64(len(payload)),
		SHA256: fmt.Sprintf("%x", hash[:]),
		Mode:   0o755,
	}
	directory := t.TempDir()
	application := &app{}
	if err := application.downloadModuleVoiceFileWithClient(
		server.Client(), server.URL, "github", directory, expected, 0,
	); err != nil {
		t.Fatalf("download failed: %v", err)
	}
	if err := verifyModuleVoiceFile(directory, expected); err != nil {
		t.Fatalf("downloaded file failed verification: %v", err)
	}
	info, err := os.Stat(filepath.Join(directory, expected.Name))
	if err != nil {
		t.Fatal(err)
	}
	if info.Mode().Perm() != 0o755 {
		t.Fatalf("mode = %o", info.Mode().Perm())
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 1 || entries[0].Name() != expected.Name {
		t.Fatalf("unexpected download artifacts: %v", entries)
	}
}

func TestRuntimeDownloadRejectsWrongHashWithoutTarget(t *testing.T) {
	payload := []byte("unexpected content")
	server := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write(payload)
	}))
	defer server.Close()
	directory := t.TempDir()
	expected := moduleVoiceFile{
		Name:   "component.bin",
		Size:   int64(len(payload)),
		SHA256: strings.Repeat("0", 64),
		Mode:   0o644,
	}
	application := &app{}
	if err := application.downloadModuleVoiceFileWithClient(
		server.Client(), server.URL, "relay", directory, expected, 0,
	); err == nil {
		t.Fatal("wrong hash unexpectedly accepted")
	}
	entries, err := os.ReadDir(directory)
	if err != nil {
		t.Fatal(err)
	}
	if len(entries) != 0 {
		t.Fatalf("failed download left files behind: %v", entries)
	}
}

func TestValidVoiceNumber(t *testing.T) {
	for _, number := range []string{"10086", "+8613800138000", "*100#"} {
		if !validVoiceNumber(number) {
			t.Fatalf("valid number rejected: %q", number)
		}
	}
	for _, number := range []string{"", "86+138", "123;ATH", "123 456", strings.Repeat("1", 33)} {
		if validVoiceNumber(number) {
			t.Fatalf("invalid number accepted: %q", number)
		}
	}
}

func TestCallModeReadyForCallSkipsSubprobeOnHotPath(t *testing.T) {
	dataDir := setupTestVoiceRuntimeDir(t)
	var probeCalls, atCalls atomic.Int32
	readyStatus := newCallModeStatus("ready", "通话模式已就绪")
	readyStatus.ADBEnabled = true
	readyStatus.UACEnabled = true
	readyStatus.InterfacesReady = true
	readyStatus.VoiceConfigured = true
	readyStatus.RuntimeDownloaded = true

	application := &app{
		dataDir:             dataDir,
		callMode:            readyStatus,
		moduleVoicePrepared: true,
		adbProbeHook: func() error {
			probeCalls.Add(1)
			return nil
		},
		callCommand: func(command, _ string, _ time.Duration, _ func() error) (string, error) {
			atCalls.Add(1)
			return "OK\r\n", nil
		},
	}

	if err := application.callModeReadyForCall(); err != nil {
		t.Fatalf("callModeReadyForCall failed: %v", err)
	}
	if probeCalls.Load() != 0 {
		t.Fatalf("expected 0 ADB subprobe calls on hot path, got %d", probeCalls.Load())
	}
	if atCalls.Load() != 0 {
		t.Fatalf("expected 0 AT calls on hot path, got %d", atCalls.Load())
	}
}

func TestCallModeRetryAndDownloadRejectConcurrentOperationWithoutProbing(t *testing.T) {
	var probeCalls atomic.Int32
	preparing := newCallModeStatus("preparing", "正在部署并验证模块侧语音运行时")
	application := &app{
		dataDir:           t.TempDir(),
		callMode:          preparing,
		callModeOperation: true,
		adbProbeHook: func() error {
			probeCalls.Add(1)
			return errors.New("unexpected probe")
		},
	}

	retryRec := httptest.NewRecorder()
	application.callModeRetryAPI(retryRec, httptest.NewRequest(http.MethodPost, "/api/call-mode/retry", nil))
	if retryRec.Code != http.StatusConflict {
		t.Fatalf("retry status=%d body=%s, want 409", retryRec.Code, retryRec.Body.String())
	}

	downloadReq := httptest.NewRequest(http.MethodPost, "/api/call-mode/download", bytes.NewBufferString(`{"confirm":true,"source":"github"}`))
	downloadRec := httptest.NewRecorder()
	application.callModeDownloadAPI(downloadRec, downloadReq)
	if downloadRec.Code != http.StatusConflict {
		t.Fatalf("download status=%d body=%s, want 409", downloadRec.Code, downloadRec.Body.String())
	}
	if probeCalls.Load() != 0 {
		t.Fatalf("expected 0 probes while operation running, got %d", probeCalls.Load())
	}
	if got := application.callModeSnapshot().State; got != "preparing" {
		t.Fatalf("callMode state overwritten to %q, want preparing", got)
	}

	// Non-idle call must also block retry before touching ADB.
	application.endCallModeOperation()
	application.callCommand = func(command, _ string, _ time.Duration, _ func() error) (string, error) {
		if command == "AT+CLCC" {
			return "+CLCC: 1,0,0,0,0,\"10086\",129\r\nOK\r\n", nil
		}
		return "OK\r\n", nil
	}
	activeRetryRec := httptest.NewRecorder()
	application.callModeRetryAPI(activeRetryRec, httptest.NewRequest(http.MethodPost, "/api/call-mode/retry", nil))
	if activeRetryRec.Code != http.StatusConflict {
		t.Fatalf("retry during active call status=%d body=%s, want 409", activeRetryRec.Code, activeRetryRec.Body.String())
	}
	if probeCalls.Load() != 0 {
		t.Fatalf("expected 0 probes during active call retry rejection, got %d", probeCalls.Load())
	}
}

func TestCallAudioStartCancelsAndRollsBackOnHangupRace(t *testing.T) {
	dataDir := setupTestVoiceRuntimeDir(t)
	readyStatus := newCallModeStatus("ready", "通话模式已就绪")
	readyStatus.ADBEnabled = true
	readyStatus.UACEnabled = true
	readyStatus.InterfacesReady = true
	readyStatus.VoiceConfigured = true
	readyStatus.RuntimeDownloaded = true

	var activeADB, maxConcurrentADB atomic.Int32
	var cleanupRan atomic.Bool
	var callActive atomic.Bool
	callActive.Store(true)
	enteredPoll := make(chan struct{}, 1)

	trackEnter := func() {
		cur := activeADB.Add(1)
		for {
			prev := maxConcurrentADB.Load()
			if cur <= prev || maxConcurrentADB.CompareAndSwap(prev, cur) {
				break
			}
		}
	}
	trackExit := func() {
		activeADB.Add(-1)
	}

	application := &app{
		dataDir:              dataDir,
		callMode:             readyStatus,
		moduleVoicePrepared:  true,
		adbReconnectDelay:    time.Millisecond,
		adbRouteStartTimeout: 5 * time.Second,
		adbProbeHook: func() error {
			trackEnter()
			defer trackExit()
			time.Sleep(15 * time.Millisecond)
			return nil
		},
		callCommand: func(command, _ string, _ time.Duration, _ func() error) (string, error) {
			switch command {
			case "AT+CLCC":
				if callActive.Load() {
					return "+CLCC: 1,0,0,0,0,\"10086\",129\r\nOK\r\n", nil
				}
				return "OK\r\n", nil
			case "ATH":
				callActive.Store(false)
				return "OK\r\n", nil
			default:
				return "OK\r\n", nil
			}
		},
	}
	application.openADB = func() (adbRunner, error) {
		trackEnter()
		return &fakeADBClient{
			onShell: func(command string) (string, int, error) {
				switch {
				case strings.Contains(command, "ACDB -> Sent VocProc Cal!") && strings.Contains(command, "test -x"):
					return "", 0, nil
				case strings.Contains(command, "VoLTE route session active on hw:0,4"):
					select {
					case enteredPoll <- struct{}{}:
					default:
					}
					return "", 1, nil
				case strings.Contains(command, "echo 0 > /sys/class/android_usb/f_audio/audio_enable"):
					cleanupRan.Store(true)
					return "", 0, nil
				default:
					return "", 0, nil
				}
			},
			closeCnt: nil,
		}, nil
	}
	// Wrap openADB to decrement activeADB on Close().
	rawOpen := application.openADB
	application.openADB = func() (adbRunner, error) {
		client, err := rawOpen()
		if err != nil {
			return nil, err
		}
		return &trackingADBRunner{adbRunner: client, onClose: trackExit}, nil
	}

	startRec := httptest.NewRecorder()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		req := httptest.NewRequest(http.MethodPost, "/api/call/audio/start", nil)
		application.callAudioStartAPI(startRec, req)
	}()

	<-enteredPoll

	// Concurrently fire a probe and hangup while audio start holds adbMu.
	var probeWG sync.WaitGroup
	probeWG.Add(1)
	go func() {
		defer probeWG.Done()
		_ = application.probeModuleADB()
	}()

	hangupRec := httptest.NewRecorder()
	application.callHangup(hangupRec, httptest.NewRequest(http.MethodPost, "/api/call/hangup", nil))

	wg.Wait()
	probeWG.Wait()

	if maxConcurrentADB.Load() > 1 {
		t.Fatalf("concurrent ADB overlap detected: max active=%d, want <= 1", maxConcurrentADB.Load())
	}
	if startRec.Code != http.StatusConflict {
		t.Fatalf("expected canceled audio start to return 409, got %d body=%s", startRec.Code, startRec.Body.String())
	}
	var startPayload codedErrorPayload
	if err := json.Unmarshal(startRec.Body.Bytes(), &startPayload); err != nil {
		t.Fatalf("decode start error body: %v (raw=%s)", err, startRec.Body.String())
	}
	if startPayload.Code != "call_ended" {
		t.Fatalf("start error code = %q, want call_ended (body=%s)", startPayload.Code, startRec.Body.String())
	}
	if hangupRec.Code != http.StatusOK {
		t.Fatalf("hangup status=%d body=%s, want 200", hangupRec.Code, hangupRec.Body.String())
	}
	if !cleanupRan.Load() {
		t.Fatal("expected module voice route cleanup to execute on hangup race")
	}
	application.moduleVoiceMu.Lock()
	routeActive := application.moduleVoiceRoute
	routeStarting := application.moduleVoiceRouteStarting
	application.moduleVoiceMu.Unlock()
	if routeActive || routeStarting {
		t.Fatalf("orphan voice route state after hangup: active=%v starting=%v", routeActive, routeStarting)
	}
}

type trackingADBRunner struct {
	adbRunner
	once    sync.Once
	onClose func()
}

func (r *trackingADBRunner) Close() {
	r.adbRunner.Close()
	r.once.Do(r.onClose)
}

func TestResetUSBATIfGoneIgnoresSingleTimeoutWhenDevicePresent(t *testing.T) {
	present := true
	application := &app{
		usbAT:               &usbAT{},
		moduleVoicePrepared: true,
		usbDevicePresent: func() bool {
			return present
		},
	}
	application.beginCall("out", "10086")

	// Single AT read timeout while USB device is still present on the bus must
	// not detach usbAT, wipe moduleVoicePrepared, or drop the active call.
	application.resetUSBATIfGone(errors.New("USB AT command timed out without response"))
	if application.usbAT == nil {
		t.Fatal("usbAT unexpectedly detached on single timeout with device still present")
	}
	if !application.isModuleVoicePrepared() {
		t.Fatal("moduleVoicePrepared unexpectedly cleared on single timeout")
	}
	if application.activeCallSession() == nil {
		t.Fatal("active call session unexpectedly terminated on single timeout")
	}

	// Timeout when USB device actually disappeared must detach.
	present = false
	application.resetUSBATIfGone(errors.New("USB AT command timed out without response"))
	if application.usbAT != nil || application.isModuleVoicePrepared() || application.activeCallSession() != nil {
		t.Fatal("expected full detach when USB device disappeared on timeout")
	}

	// Explicit USB transport disconnect detaches even if inventory probe has not updated.
	present = true
	application.usbAT = &usbAT{}
	application.setModuleVoicePrepared(true)
	application.resetUSBATIfGone(errors.New("USB bulk read: LIBUSB_ERROR_NO_DEVICE"))
	if application.usbAT != nil || application.isModuleVoicePrepared() {
		t.Fatal("expected detach on LIBUSB_ERROR_NO_DEVICE")
	}
}

func readyTestATResponder(command string, _ time.Duration) (string, error) {
	switch command {
	case `AT+QCFG="USBCFG"`:
		return "+QCFG: \"usbcfg\",0x2CA3,0x4006,1,1,1,1,1,1,1\r\nOK\r\n", nil
	case `AT+QCFG="ims"`:
		return "+QCFG: \"ims\",1,1\r\nOK\r\n", nil
	case `AT+QCFG="volte_disable"`:
		return "+QCFG: \"volte/disable\",0\r\nOK\r\n", nil
	case "AT+QADBKEY?":
		return "+QADBKEY: 28017138\r\nOK\r\n", nil
	case "AT+CGSN":
		return "866069053120521\r\nOK\r\n", nil
	case "AT+CGMR", "ATI":
		return "QDC507GLEFM21\r\nOK\r\n", nil
	default:
		return "OK\r\n", nil
	}
}

func TestPostEnumerationADBSettleGateHoldsInspectAndAutoRecovers(t *testing.T) {
	var probeCalls atomic.Int32
	enumID := "0x2122000:0x10020da99"
	application := &app{
		dataDir:                    t.TempDir(),
		adbReenumerationSettleWait: 80 * time.Millisecond,
		atCommandHook:              readyTestATResponder,
		usbDiscoverHook: func() *usbDeviceStatus {
			return &usbDeviceStatus{
				VendorID:      "2ca3",
				ProductID:     "4006",
				LocationID:    "0x2122000",
				EnumerationID: enumID,
				Interfaces: []usbInterfaceStatus{
					{Number: 2, Class: 255},
					{Number: 6, Class: 255},
				},
			}
		},
		adbProbeHook: func() error {
			probeCalls.Add(1)
			return nil
		},
	}

	// Simulate post-reboot / post-unplug detach followed by fresh enumeration.
	application.markUSBATDetached("simulated reboot")

	duringSettle := application.currentCallModeStatus()
	if duringSettle.State != "verifying_usb" {
		t.Fatalf("state during settle = %q, want verifying_usb (detail=%q)", duringSettle.State, duringSettle.Detail)
	}
	if probeCalls.Load() != 0 {
		t.Fatalf("expected 0 ADB probes during post-enumeration settle window, got %d", probeCalls.Load())
	}

	// After the settle delay elapses, the next poll must automatically probe ADB
	// and advance out of verifying_usb (here to needs_download since temp dir has no runtime).
	time.Sleep(95 * time.Millisecond)
	afterSettle := application.currentCallModeStatus()
	if probeCalls.Load() != 1 {
		t.Fatalf("expected 1 ADB probe after settle elapsed, got %d", probeCalls.Load())
	}
	if afterSettle.State != "needs_download" {
		t.Fatalf("state after settle = %q, want needs_download (detail=%q)", afterSettle.State, afterSettle.Detail)
	}
}

func TestForeignUSBConflictBlocksEnableAndExplainsCulprit(t *testing.T) {
	var probeCalls, rebootCalls atomic.Int32
	application := &app{
		dataDir: t.TempDir(),
		atCommandHook: func(command string, timeout time.Duration) (string, error) {
			if command == "AT+CFUN=1,1" {
				rebootCalls.Add(1)
			}
			return readyTestATResponder(command, timeout)
		},
		usbDiscoverHook: func() *usbDeviceStatus {
			return &usbDeviceStatus{
				VendorID:      "2ca3",
				ProductID:     "4006",
				LocationID:    "0x2122000",
				EnumerationID: "0x2122000:0x10020da23",
				Interfaces: []usbInterfaceStatus{
					{Number: 2, Class: 255, ExclusiveOwner: fmt.Sprintf("pid %d, djonehubd", os.Getpid())},
					{Number: 3, Class: 255, ExclusiveOwner: "pid 5496, djonehub-macos"},
					{Number: 4, Class: 2, ExclusiveOwner: "AppleUserECM"},
					{Number: 6, Class: 255},
				},
			}
		},
		adbProbeHook: func() error {
			probeCalls.Add(1)
			return nil
		},
	}

	inspected := application.inspectCallMode()
	if inspected.State != "needs_interface_recovery" {
		t.Fatalf("inspected.State = %q, want needs_interface_recovery", inspected.State)
	}
	if !strings.Contains(inspected.Detail, "djonehub-macos") || !strings.Contains(inspected.Detail, "com.jamie.djonehub") {
		t.Fatalf("expected culprit guidance in inspect detail, got %q", inspected.Detail)
	}
	if !inspected.ADBAuthorizationRequired || !inspected.RequiresADBAuthorizationConfirmation {
		t.Fatalf("expected authorization confirmation flags on conflict status: %#v", inspected)
	}

	application.runCallModeEnable(true)
	failed := application.callModeSnapshot()
	if failed.State != "failed" {
		t.Fatalf("runCallModeEnable state = %q, want failed", failed.State)
	}
	if !strings.Contains(failed.Detail, "djonehub-macos") {
		t.Fatalf("expected culprit in failed detail, got %q", failed.Detail)
	}
	if probeCalls.Load() != 0 || rebootCalls.Load() != 0 {
		t.Fatalf("expected 0 probes and 0 reboots under foreign conflict, got probe=%d reboot=%d", probeCalls.Load(), rebootCalls.Load())
	}
}

func TestNeedsInterfaceRecoveryAfterRebootTimeoutSetsAuthorizationFlags(t *testing.T) {
	var mu sync.Mutex
	enumID := "0x2122000:0x1001"
	rebooted := false
	var firstPostRebootProbeAt, newEnumAt time.Time
	var probeCount atomic.Int32

	application := &app{
		dataDir:                    t.TempDir(),
		adbReenumerationSettleWait: 80 * time.Millisecond,
		callModeRebootVerifyWait:   350 * time.Millisecond,
		callCommand: func(command, _ string, _ time.Duration, _ func() error) (string, error) {
			if command == "AT+CLCC" {
				return "OK\r\n", nil
			}
			return "OK\r\n", nil
		},
		atCommandHook: func(command string, timeout time.Duration) (string, error) {
			if command == "AT+CFUN=1,1" {
				mu.Lock()
				rebooted = true
				enumID = "0x2122000:0x2002"
				newEnumAt = time.Now()
				mu.Unlock()
				return "OK\r\n", nil
			}
			return readyTestATResponder(command, timeout)
		},
		usbDiscoverHook: func() *usbDeviceStatus {
			mu.Lock()
			currentEnum := enumID
			mu.Unlock()
			return &usbDeviceStatus{
				VendorID:      "2ca3",
				ProductID:     "4006",
				LocationID:    "0x2122000",
				EnumerationID: currentEnum,
				Interfaces: []usbInterfaceStatus{
					{Number: 2, Class: 255},
					{Number: 6, Class: 255},
				},
			}
		},
		adbProbeHook: func() error {
			mu.Lock()
			isPostReboot := rebooted
			if isPostReboot && firstPostRebootProbeAt.IsZero() {
				firstPostRebootProbeAt = time.Now()
			}
			mu.Unlock()
			probeCount.Add(1)
			return errors.New("等待模块 ADB 数据超时（需要 24 字节，得到 0）")
		},
	}

	application.runCallModeEnable(true)
	finalStatus := application.callModeSnapshot()
	if finalStatus.State != "needs_interface_recovery" {
		t.Fatalf("final state = %q, want needs_interface_recovery (detail=%q)", finalStatus.State, finalStatus.Detail)
	}
	if !finalStatus.ADBAuthorizationRequired || !finalStatus.RequiresADBAuthorizationConfirmation {
		t.Fatalf("missing authorization confirmation flags on timeout recovery status: %#v", finalStatus)
	}
	if probeCount.Load() < 2 {
		t.Fatalf("expected pre-reboot and post-reboot ADB probes, got %d", probeCount.Load())
	}
	mu.Lock()
	waited := firstPostRebootProbeAt.Sub(newEnumAt)
	mu.Unlock()
	if waited < 70*time.Millisecond {
		t.Fatalf("post-reboot ADB probe fired too early after new enumeration: waited=%v, want >= 70ms", waited)
	}
}

func TestCallHangupAlreadyIdleStopsActiveModuleVoiceRouteAndInvalidatesCache(t *testing.T) {
	t.Run("cleans up active route and invalidates cache", func(t *testing.T) {
		var callActive atomic.Bool
		callActive.Store(true)
		var athSent atomic.Bool
		var cleanupRan atomic.Bool

		application := &app{
			dataDir:           t.TempDir(),
			adbReconnectDelay: time.Millisecond,
			callCommand: func(command, _ string, _ time.Duration, _ func() error) (string, error) {
				switch command {
				case "AT+CLCC":
					if callActive.Load() {
						return "+CLCC: 1,0,0,0,0,\"10086\",129\r\nOK\r\n", nil
					}
					return "OK\r\n", nil
				case "ATH":
					athSent.Store(true)
					return "OK\r\n", nil
				default:
					return "OK\r\n", nil
				}
			},
			openADB: func() (adbRunner, error) {
				return &fakeADBClient{
					onShell: func(command string) (string, int, error) {
						if strings.Contains(command, "echo 0 > /sys/class/android_usb/f_audio/audio_enable") {
							cleanupRan.Store(true)
						}
						return "", 0, nil
					},
				}, nil
			},
		}

		// Warm call state cache with an active call and mark module voice route active.
		if state := application.currentCallState(); state.State != "active" {
			t.Fatalf("initial call state = %q, want active", state.State)
		}
		application.setModuleVoiceRoute(true)

		// Remote party hangs up right before the user clicks hangup in the app.
		callActive.Store(false)

		rec := httptest.NewRecorder()
		application.callHangup(rec, httptest.NewRequest(http.MethodPost, "/api/call/hangup", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("hangup status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode hangup body: %v", err)
		}
		if payload["accepted"] != true || payload["already_idle"] != true {
			t.Fatalf("unexpected hangup payload: %#v", payload)
		}
		if athSent.Load() {
			t.Fatal("ATH should not be sent when AT+CLCC is already idle")
		}
		if !cleanupRan.Load() {
			t.Fatal("expected module voice route cleanup to run when hangup observes already_idle")
		}
		application.moduleVoiceMu.Lock()
		routeActive := application.moduleVoiceRoute
		application.moduleVoiceMu.Unlock()
		if routeActive {
			t.Fatal("moduleVoiceRoute remained true after already_idle hangup cleanup")
		}
		if cached := application.cachedCallState(); cached.State != "idle" {
			t.Fatalf("cachedCallState after already_idle hangup = %q, want idle", cached.State)
		}
	})

	t.Run("propagates cleanup warning when already_idle rollback fails", func(t *testing.T) {
		application := &app{
			dataDir:           t.TempDir(),
			adbReconnectDelay: time.Millisecond,
			callCommand: func(command, _ string, _ time.Duration, _ func() error) (string, error) {
				if command == "AT+CLCC" {
					return "OK\r\n", nil
				}
				return "OK\r\n", nil
			},
			openADB: func() (adbRunner, error) {
				return nil, errors.New("adb busy")
			},
		}
		application.setModuleVoiceRoute(true)

		rec := httptest.NewRecorder()
		application.callHangup(rec, httptest.NewRequest(http.MethodPost, "/api/call/hangup", nil))
		if rec.Code != http.StatusOK {
			t.Fatalf("hangup status = %d, want 200 (body=%s)", rec.Code, rec.Body.String())
		}
		var payload map[string]any
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode hangup body: %v", err)
		}
		warning, _ := payload["warning"].(string)
		if !strings.Contains(warning, "通话已挂断，但模块音频路由清理未完全确认：") {
			t.Fatalf("warning = %q, want cleanup warning prefix", warning)
		}
	})
}

func TestCallAudioStartReturnsCodedErrorsForLifecycleVsFailure(t *testing.T) {
	dataDir := setupTestVoiceRuntimeDir(t)
	readyStatus := newCallModeStatus("ready", "通话模式已就绪")
	readyStatus.ADBEnabled = true
	readyStatus.UACEnabled = true
	readyStatus.InterfacesReady = true
	readyStatus.VoiceConfigured = true
	readyStatus.RuntimeDownloaded = true

	t.Run("call mode not ready", func(t *testing.T) {
		application := &app{
			dataDir:           t.TempDir(),
			callMode:          newCallModeStatus("preparing", "正在准备"),
			callModeOperation: true,
		}
		rec := httptest.NewRecorder()
		application.callAudioStartAPI(rec, httptest.NewRequest(http.MethodPost, "/api/call/audio/start", nil))
		if rec.Code != http.StatusConflict {
			t.Fatalf("status = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
		}
		var payload codedErrorPayload
		if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
			t.Fatalf("decode body: %v", err)
		}
		if payload.Code != "call_mode_not_ready" {
			t.Fatalf("code = %q, want call_mode_not_ready", payload.Code)
		}
	})

	cases := []struct {
		name        string
		clccResp    string
		wantCode    string
		wantMessage string
	}{
		{
			name:        "idle call",
			clccResp:    "OK\r\n",
			wantCode:    "call_not_active",
			wantMessage: "当前没有通话中的呼叫，未启动通话音频路由",
		},
		{
			name:     "unknown AT error",
			clccResp: "ERROR\r\n",
			wantCode: "call_state_unknown",
		},
		{
			name:     "dialing not yet active",
			clccResp: "+CLCC: 1,0,2,0,0,\"10086\",129\r\nOK\r\n",
			wantCode: "call_state_not_active",
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			application := &app{
				dataDir:             dataDir,
				callMode:            readyStatus,
				moduleVoicePrepared: true,
				callCommand: func(command, _ string, _ time.Duration, _ func() error) (string, error) {
					if command == "AT+CLCC" {
						return tc.clccResp, nil
					}
					return "OK\r\n", nil
				},
			}
			rec := httptest.NewRecorder()
			application.callAudioStartAPI(rec, httptest.NewRequest(http.MethodPost, "/api/call/audio/start", nil))
			if rec.Code != http.StatusConflict {
				t.Fatalf("status = %d, want 409 (body=%s)", rec.Code, rec.Body.String())
			}
			var payload codedErrorPayload
			if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
				t.Fatalf("decode body: %v", err)
			}
			if payload.Code != tc.wantCode {
				t.Fatalf("code = %q, want %q (body=%s)", payload.Code, tc.wantCode, rec.Body.String())
			}
			if tc.wantMessage != "" && payload.Error != tc.wantMessage {
				t.Fatalf("error = %q, want %q", payload.Error, tc.wantMessage)
			}
		})
	}
}

func TestCallModeVoiceConfigurationNASOptionalFieldsAndPolicies(t *testing.T) {
	if v, ok, err := parseCallModeCEMODE("AT+CEMODE?\r\n+CEMODE: 2\r\nOK"); err != nil || !ok || v != 2 {
		t.Fatalf("parseCallModeCEMODE valid = (%d,%v,%v)", v, ok, err)
	}
	if _, ok, err := parseCallModeCEMODE("OK\r\n"); err != nil || ok {
		t.Fatalf("parseCallModeCEMODE plain OK = (%v,%v), want (false,nil)", ok, err)
	}
	if _, ok, err := parseCallModeCEMODE("+CME ERROR: 4\r\n"); err != nil || ok {
		t.Fatalf("parseCallModeCEMODE ERROR = (%v,%v), want (false,nil)", ok, err)
	}
	if _, _, err := parseCallModeCEMODE("+CEMODE: 5\r\nOK"); err == nil {
		t.Fatal("parseCallModeCEMODE accepted out-of-range value 5")
	}

	if v, ok, err := parseCallModeCVMOD("AT+CVMOD?\r\n+CVMOD: 3\r\nOK"); err != nil || !ok || v != 3 {
		t.Fatalf("parseCallModeCVMOD valid = (%d,%v,%v)", v, ok, err)
	}
	if _, ok, err := parseCallModeCVMOD("ERROR\r\n"); err != nil || ok {
		t.Fatalf("parseCallModeCVMOD ERROR = (%v,%v), want (false,nil)", ok, err)
	}
	if _, _, err := parseCallModeCVMOD("+CVMOD: 9\r\nOK"); err == nil {
		t.Fatal("parseCallModeCVMOD accepted out-of-range value 9")
	}

	if v, ok, err := parseCallModeServiceDomain("AT+QCFG=\"servicedomain\"\r\n+QCFG: \"servicedomain\",2\r\nOK"); err != nil || !ok || v != 2 {
		t.Fatalf("parseCallModeServiceDomain valid = (%d,%v,%v)", v, ok, err)
	}
	if _, _, err := parseCallModeServiceDomain("+QCFG: \"servicedomain\",3\r\nOK"); err == nil {
		t.Fatal("parseCallModeServiceDomain accepted out-of-range value 3")
	}

	// ready() 仅由 IMS/VoLTECapability/VoLTEDisabled 决定，不因可选 NAS 字段改变
	baseCfg := callModeVoiceConfiguration{
		IMS: 1, VoLTECapability: 1, VoLTEDisabled: 0,
		CEMODE: intPtr(2), CVMOD: intPtr(3), ServiceDomain: intPtr(2),
	}
	if !baseCfg.ready() {
		t.Fatal("ready() must remain true regardless of optional NAS fields")
	}
	badCfg := baseCfg.clone()
	badCfg.CEMODE = intPtr(4)
	if err := badCfg.validate(); err == nil {
		t.Fatal("validate() accepted CEMODE=4")
	}

	// 中国广电 46015 -> CEMODE=3, CVMOD=1, ServiceDomain=1
	broadnet := desiredVoiceCentricNASModes("460151057900591", `+COPS: 0,2,"46015",7`, "+CREG: 0,0", baseCfg)
	if *broadnet.CEMODE != 3 || *broadnet.CVMOD != 1 || *broadnet.ServiceDomain != 1 {
		t.Fatalf("46015 target = cemode=%d cvmod=%d sd=%d, want 3/1/1", *broadnet.CEMODE, *broadnet.CVMOD, *broadnet.ServiceDomain)
	}
	// 非 46015 但 CREG=3（CS 拒绝）-> 同样走纯 PS 策略
	csDenied := desiredVoiceCentricNASModes("405854000000001", `+COPS: 0,2,"405854",7`, "+CREG: 0,3", baseCfg)
	if *csDenied.CEMODE != 3 || *csDenied.CVMOD != 1 || *csDenied.ServiceDomain != 1 {
		t.Fatalf("CREG=3 target = cemode=%d cvmod=%d sd=%d, want 3/1/1", *csDenied.CEMODE, *csDenied.CVMOD, *csDenied.ServiceDomain)
	}
	// 双域运营商（中国移动 46000）-> 保留 CVMOD=3 与 ServiceDomain=2，避免破坏 SGs 短信
	dualDomain := desiredVoiceCentricNASModes("460001234567890", `+COPS: 0,2,"46000",7`, "+CREG: 0,1", baseCfg)
	if *dualDomain.CEMODE != 1 || *dualDomain.CVMOD != 3 || *dualDomain.ServiceDomain != 2 {
		t.Fatalf("dual-domain target = cemode=%d cvmod=%d sd=%d, want 1/3/2", *dualDomain.CEMODE, *dualDomain.CVMOD, *dualDomain.ServiceDomain)
	}
	// 未返回可选字段时保持 nil
	minimal := callModeVoiceConfiguration{IMS: 1, VoLTECapability: 1, VoLTEDisabled: 0}
	minimalTarget := desiredVoiceCentricNASModes("460151057900591", "", "+CREG: 0,3", minimal)
	if minimalTarget.CEMODE != nil || minimalTarget.CVMOD != nil || minimalTarget.ServiceDomain != nil {
		t.Fatalf("nil optional NAS fields should remain nil: %+v", minimalTarget)
	}
}

func TestApplyCallModeVoiceConfigurationHandlesWritableAndReadOnlyCEMODE(t *testing.T) {
	t.Run("tolerates read-only AT+CEMODE (+CME ERROR: 4) while verifying CVMOD and ServiceDomain", func(t *testing.T) {
		cvmod := 3
		sd := 2
		application := &app{
			atCommandHook: func(command string, _ time.Duration) (string, error) {
				switch command {
				case `AT+QCFG="ims"`:
					return "+QCFG: \"ims\",1,1\r\nOK\r\n", nil
				case `AT+QCFG="volte_disable"`:
					return "+QCFG: \"volte/disable\",0\r\nOK\r\n", nil
				case "AT+CEMODE?":
					return "+CEMODE: 2\r\nOK\r\n", nil
				case "AT+CEMODE=3":
					return "+CME ERROR: 4\r\n", nil
				case "AT+CVMOD?":
					return fmt.Sprintf("+CVMOD: %d\r\nOK\r\n", cvmod), nil
				case "AT+CVMOD=1":
					cvmod = 1
					return "OK\r\n", nil
				case `AT+QCFG="servicedomain"`:
					return fmt.Sprintf("+QCFG: \"servicedomain\",%d\r\nOK\r\n", sd), nil
				case `AT+QCFG="servicedomain",1,1`:
					sd = 1
					return "OK\r\n", nil
				default:
					return "OK\r\n", nil
				}
			},
		}
		target := callModeVoiceConfiguration{
			IMS: 1, VoLTECapability: 1, VoLTEDisabled: 0,
			CEMODE: intPtr(3), CVMOD: intPtr(1), ServiceDomain: intPtr(1),
		}
		cemodeUnsupported, changed, err := application.applyCallModeVoiceConfigurationDetailed(target)
		if err != nil {
			t.Fatalf("applyCallModeVoiceConfigurationDetailed failed: %v", err)
		}
		if !cemodeUnsupported || !changed {
			t.Fatalf("cemodeUnsupported=%v changed=%v, want true/true", cemodeUnsupported, changed)
		}
	})

	t.Run("verifies writable AT+CEMODE readback and rejects silent mismatch", func(t *testing.T) {
		application := &app{
			atCommandHook: func(command string, _ time.Duration) (string, error) {
				switch command {
				case `AT+QCFG="ims"`:
					return "+QCFG: \"ims\",1,1\r\nOK\r\n", nil
				case `AT+QCFG="volte_disable"`:
					return "+QCFG: \"volte/disable\",0\r\nOK\r\n", nil
				case "AT+CEMODE?":
					return "+CEMODE: 2\r\nOK\r\n", nil
				case "AT+CEMODE=3":
					// 假装返回 OK，但回读依然是 2，必须触发回读不一致错误
					return "OK\r\n", nil
				default:
					return "OK\r\n", nil
				}
			},
		}
		target := callModeVoiceConfiguration{
			IMS: 1, VoLTECapability: 1, VoLTEDisabled: 0,
			CEMODE: intPtr(3),
		}
		if err := application.applyCallModeVoiceConfiguration(target); err == nil {
			t.Fatal("expected read-back mismatch error when accepted AT+CEMODE=3 read back 2")
		}
	})
}

func TestRunCallModeEnableReadOnlyCEMODERecoversADBAndSkipsUnnecessaryReboot(t *testing.T) {
	t.Run("submits QADBKEY during needs_interface_recovery even when read-only CEMODE differs", func(t *testing.T) {
		var mu sync.Mutex
		enumID := "0x2122000:0x1001"
		rebooted := false
		sawQADBKey := false

		application := &app{
			dataDir:                    t.TempDir(),
			adbReenumerationSettleWait: 10 * time.Millisecond,
			callModeRebootVerifyWait:   200 * time.Millisecond,
			callCommand: func(command, _ string, _ time.Duration, _ func() error) (string, error) {
				return "OK\r\n", nil
			},
			atCommandHook: func(command string, timeout time.Duration) (string, error) {
				switch {
				case command == "AT+CEMODE?":
					return "+CEMODE: 0\r\nOK\r\n", nil
				case strings.HasPrefix(command, "AT+CEMODE="):
					return "+CME ERROR: 4\r\n", nil
				case command == "AT+CVMOD?":
					return "+CVMOD: 1\r\nOK\r\n", nil
				case command == `AT+QCFG="servicedomain"`:
					return "+QCFG: \"servicedomain\",1\r\nOK\r\n", nil
				case command == "AT+CIMI":
					return "460151057900591\r\nOK\r\n", nil
				case command == "AT+COPS?":
					return "+COPS: 0,2,\"46015\",7\r\nOK\r\n", nil
				case command == "AT+CREG?":
					return "+CREG: 0,0\r\nOK\r\n", nil
				case strings.HasPrefix(command, `AT+QADBKEY="`):
					mu.Lock()
					sawQADBKey = true
					mu.Unlock()
					return "OK\r\n", nil
				case command == "AT+CFUN=1,1":
					mu.Lock()
					rebooted = true
					enumID = "0x2122000:0x2002"
					mu.Unlock()
					return "OK\r\n", nil
				default:
					return readyTestATResponder(command, timeout)
				}
			},
			usbDiscoverHook: func() *usbDeviceStatus {
				mu.Lock()
				currentEnum := enumID
				mu.Unlock()
				return &usbDeviceStatus{
					VendorID:      "2ca3",
					ProductID:     "4006",
					LocationID:    "0x2122000",
					EnumerationID: currentEnum,
					Interfaces:    []usbInterfaceStatus{{Number: 2, Class: 255}, {Number: 6, Class: 255}},
				}
			},
			adbProbeHook: func() error {
				mu.Lock()
				ok := rebooted
				mu.Unlock()
				if ok {
					return nil
				}
				return errors.New("ADB timeout")
			},
		}

		application.runCallModeEnable(true)
		mu.Lock()
		gotKey := sawQADBKey
		gotReboot := rebooted
		mu.Unlock()
		if !gotKey || !gotReboot {
			t.Fatalf("expected QADBKEY and reboot during interface recovery with read-only CEMODE, got key=%v reboot=%v status=%+v",
				gotKey, gotReboot, application.callModeSnapshot())
		}
	})

	t.Run("skips reboot when ADB is healthy and only read-only CEMODE differs", func(t *testing.T) {
		var sawReboot atomic.Bool
		application := &app{
			dataDir: t.TempDir(),
			callCommand: func(command, _ string, _ time.Duration, _ func() error) (string, error) {
				return "OK\r\n", nil
			},
			atCommandHook: func(command string, timeout time.Duration) (string, error) {
				switch {
				case command == "AT+CEMODE?":
					return "+CEMODE: 0\r\nOK\r\n", nil
				case strings.HasPrefix(command, "AT+CEMODE="):
					return "+CME ERROR: 4\r\n", nil
				case command == "AT+CVMOD?":
					return "+CVMOD: 1\r\nOK\r\n", nil
				case command == `AT+QCFG="servicedomain"`:
					return "+QCFG: \"servicedomain\",1\r\nOK\r\n", nil
				case command == "AT+CIMI":
					return "460151057900591\r\nOK\r\n", nil
				case command == "AT+COPS?":
					return "+COPS: 0,2,\"46015\",7\r\nOK\r\n", nil
				case command == "AT+CREG?":
					return "+CREG: 0,0\r\nOK\r\n", nil
				case command == "AT+CFUN=1,1":
					sawReboot.Store(true)
					return "OK\r\n", nil
				default:
					return readyTestATResponder(command, timeout)
				}
			},
			usbDiscoverHook: func() *usbDeviceStatus {
				return &usbDeviceStatus{
					VendorID:      "2ca3",
					ProductID:     "4006",
					LocationID:    "0x2122000",
					EnumerationID: "0x2122000:0x1001",
					Interfaces:    []usbInterfaceStatus{{Number: 2, Class: 255}, {Number: 6, Class: 255}},
				}
			},
			adbProbeHook: func() error { return nil },
		}

		application.runCallModeEnable(false)
		if sawReboot.Load() {
			t.Fatal("must NOT reboot modem when ADB is healthy and only read-only CEMODE differed")
		}
		if got := application.callModeSnapshot().State; got != "needs_download" {
			t.Fatalf("expected finishCallModeAfterUSB -> needs_download, got %q", got)
		}
	})

	t.Run("preserves pure-PS NAS config when SIM/carrier cannot be identified during enable", func(t *testing.T) {
		var sawOverwrite atomic.Bool
		application := &app{
			dataDir: t.TempDir(),
			callCommand: func(command, _ string, _ time.Duration, _ func() error) (string, error) {
				return "OK\r\n", nil
			},
			atCommandHook: func(command string, timeout time.Duration) (string, error) {
				switch {
				case command == "AT+CEMODE?":
					return "+CEMODE: 0\r\nOK\r\n", nil
				case command == "AT+CVMOD?":
					return "+CVMOD: 1\r\nOK\r\n", nil
				case command == `AT+QCFG="servicedomain"`:
					return "+QCFG: \"servicedomain\",1\r\nOK\r\n", nil
				case command == "AT+CIMI", command == "AT+COPS?", command == "AT+CREG?":
					return "ERROR\r\n", nil
				case strings.HasPrefix(command, "AT+CVMOD="), strings.HasPrefix(command, `AT+QCFG="servicedomain",`):
					sawOverwrite.Store(true)
					return "OK\r\n", nil
				default:
					return readyTestATResponder(command, timeout)
				}
			},
			usbDiscoverHook: func() *usbDeviceStatus {
				return &usbDeviceStatus{
					VendorID:      "2ca3",
					ProductID:     "4006",
					LocationID:    "0x2122000",
					EnumerationID: "0x2122000:0x1001",
					Interfaces:    []usbInterfaceStatus{{Number: 2, Class: 255}, {Number: 6, Class: 255}},
				}
			},
			adbProbeHook: func() error { return nil },
		}

		application.runCallModeEnable(false)
		if sawOverwrite.Load() {
			t.Fatal("must NOT overwrite pure-PS CVMOD/ServiceDomain when SIM/carrier is unreadable")
		}
	})
}
