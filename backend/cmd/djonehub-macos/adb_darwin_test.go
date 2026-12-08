//go:build darwin && cgo

package main

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestADBHeaderRoundTrip(t *testing.T) {
	payload := []byte("host::DJOneHub\x00")
	command := adbCommand("CNXN")
	header := adbEncodeHeader(command, adbVersion, adbMaxPayload, payload)
	if len(header) != 24 {
		t.Fatalf("header length = %d", len(header))
	}
	if got := leUint32(header[0:]); got != command {
		t.Fatalf("command = 0x%x", got)
	}
	if got := leUint32(header[12:]); got != uint32(len(payload)) {
		t.Fatalf("payload length = %d", got)
	}
	if got := leUint32(header[16:]); got != adbChecksum(payload) {
		t.Fatalf("checksum = %d", got)
	}
	if got := leUint32(header[20:]); got != command^0xffffffff {
		t.Fatalf("magic = 0x%x", got)
	}
}

func TestADBStatusUsesUnpredictableToken(t *testing.T) {
	seen := make(map[string]struct{}, 64)
	for index := 0; index < 64; index++ {
		token := adbToken()
		if len(token) < 16 {
			t.Fatalf("token too short: %q", token)
		}
		if _, err := hex.DecodeString(token); err != nil {
			t.Fatalf("token is not hex: %q", token)
		}
		if _, exists := seen[token]; exists {
			t.Fatalf("duplicate token: %q", token)
		}
		seen[token] = struct{}{}
		raw := "output\n__DJ_STATUS_" + token + "_17__\n"
		status, ok := parseADBStatus(raw, token)
		if !ok || status != 17 {
			t.Fatalf("status = %d, %v", status, ok)
		}
	}
}

func TestADBStatusParserRejectsTrailingDataAndOutOfRangeValues(t *testing.T) {
	token := "0123456789abcdef"
	for _, raw := range []string{
		"__DJ_STATUS_" + token + "_0x__",
		"__DJ_STATUS_" + token + "_-1__",
		"__DJ_STATUS_" + token + "_256__",
	} {
		if _, ok := parseADBStatus(raw, token); ok {
			t.Fatalf("invalid status unexpectedly accepted: %q", raw)
		}
	}
}

func TestADBSyncDonePacketUsesTimestampWordWithoutPayload(t *testing.T) {
	const timestamp = uint32(0x12345678)
	packet := adbSyncDonePacket(timestamp)
	if len(packet) != 8 {
		t.Fatalf("DONE packet length = %d, want 8", len(packet))
	}
	if string(packet[:4]) != "DONE" {
		t.Fatalf("DONE packet identifier = %q", packet[:4])
	}
	if got := leUint32(packet[4:]); got != timestamp {
		t.Fatalf("DONE timestamp = 0x%x, want 0x%x", got, timestamp)
	}
}

func TestOpenDJIUSBADBWithRetryRecoversFromTransientAccess(t *testing.T) {
	t.Run("recovers after transient LIBUSB_ERROR_ACCESS", func(t *testing.T) {
		attempts := 0
		sleeps := 0
		sentinel := &adbClient{iface: 6}
		client, err := openDJIUSBADBWithRetry(
			8,
			10*time.Millisecond,
			func(time.Duration) { sleeps++ },
			func() (*adbClient, bool, error) {
				attempts++
				if attempts < 3 {
					return nil, true, errors.New("占用 USB ADB interface 6：LIBUSB_ERROR_ACCESS（接口正被其他 USB 句柄独占；若本机运行了 Android adb 服务，请执行 adb kill-server 后重试）")
				}
				return sentinel, false, nil
			},
		)
		if err != nil {
			t.Fatalf("expected recovery, got error: %v", err)
		}
		if client != sentinel {
			t.Fatalf("returned unexpected client: %p", client)
		}
		if attempts != 3 || sleeps != 2 {
			t.Fatalf("attempts=%d sleeps=%d, want 3/2", attempts, sleeps)
		}
	})

	t.Run("stops after max attempts with actionable error", func(t *testing.T) {
		attempts := 0
		sleeps := 0
		_, err := openDJIUSBADBWithRetry(
			adbOpenMaxAttempts,
			10*time.Millisecond,
			func(time.Duration) { sleeps++ },
			func() (*adbClient, bool, error) {
				attempts++
				return nil, true, errors.New("占用 USB ADB interface 6：LIBUSB_ERROR_ACCESS（接口正被其他 USB 句柄独占；若本机运行了 Android adb 服务，请执行 adb kill-server 后重试）")
			},
		)
		if err == nil || !strings.Contains(err.Error(), "LIBUSB_ERROR_ACCESS") || !strings.Contains(err.Error(), "adb kill-server") {
			t.Fatalf("unexpected final error: %v", err)
		}
		if attempts != adbOpenMaxAttempts || sleeps != adbOpenMaxAttempts-1 {
			t.Fatalf("attempts=%d sleeps=%d, want %d/%d", attempts, sleeps, adbOpenMaxAttempts, adbOpenMaxAttempts-1)
		}
	})

	t.Run("non-transient error does not retry", func(t *testing.T) {
		attempts := 0
		sleeps := 0
		_, err := openDJIUSBADBWithRetry(
			adbOpenMaxAttempts,
			10*time.Millisecond,
			func(time.Duration) { sleeps++ },
			func() (*adbClient, bool, error) {
				attempts++
				return nil, false, errors.New("libusb init: LIBUSB_ERROR_OTHER")
			},
		)
		if err == nil {
			t.Fatal("expected error")
		}
		if attempts != 1 || sleeps != 0 {
			t.Fatalf("attempts=%d sleeps=%d, want 1/0", attempts, sleeps)
		}
	})
}

type fakeADBClient struct {
	mu       sync.Mutex
	closed   bool
	onShell  func(command string) (string, int, error)
	onPush   func(remotePath string, data []byte) error
	closeCnt *atomic.Int32
}

func (f *fakeADBClient) shellChecked(command string, _ time.Duration) (string, int, error) {
	f.mu.Lock()
	closed := f.closed
	f.mu.Unlock()
	if closed {
		return "", 0, errors.New("ADB 通道未打开")
	}
	return f.onShell(command)
}

func (f *fakeADBClient) push(data []byte, remotePath string, _ uint32, _ time.Duration) error {
	f.mu.Lock()
	closed := f.closed
	f.mu.Unlock()
	if closed {
		return errors.New("ADB 通道未打开")
	}
	if f.onPush != nil {
		return f.onPush(remotePath, data)
	}
	return nil
}

func (f *fakeADBClient) Close() {
	f.mu.Lock()
	if !f.closed {
		f.closed = true
		if f.closeCnt != nil {
			f.closeCnt.Add(1)
		}
	}
	f.mu.Unlock()
}

func setupTestVoiceRuntimeDir(t *testing.T) string {
	t.Helper()
	baseDir := t.TempDir()
	runtimeDir := filepath.Join(baseDir, "voice-runtime", moduleVoiceVersion)
	if err := os.MkdirAll(runtimeDir, 0o700); err != nil {
		t.Fatal(err)
	}
	origFiles := moduleVoiceFiles
	fakeFiles := make([]moduleVoiceFile, 0, len(origFiles))
	for _, spec := range origFiles {
		payload := []byte("fake-runtime-" + spec.Name)
		sum := sha256.Sum256(payload)
		if err := os.WriteFile(filepath.Join(runtimeDir, spec.Name), payload, spec.Mode); err != nil {
			t.Fatal(err)
		}
		fakeFiles = append(fakeFiles, moduleVoiceFile{
			Name:   spec.Name,
			Size:   int64(len(payload)),
			SHA256: fmt.Sprintf("%x", sum[:]),
			Mode:   spec.Mode,
		})
	}
	moduleVoiceFiles = fakeFiles
	t.Cleanup(func() {
		moduleVoiceFiles = origFiles
	})
	return baseDir
}

func TestStartModuleVoiceRouteSkipsRepushAndReusesSingleADBHandle(t *testing.T) {
	t.Run("fast path skips 1MB repush and reuses one handle across polls and stop", func(t *testing.T) {
		dataDir := setupTestVoiceRuntimeDir(t)
		var opens, closes, pushes, readyPolls atomic.Int32
		application := &app{
			dataDir:              dataDir,
			moduleVoicePrepared:  true,
			adbReconnectDelay:    time.Millisecond,
			adbRouteStartTimeout: 2 * time.Second,
		}
		application.openADB = func() (adbRunner, error) {
			opens.Add(1)
			return &fakeADBClient{
				closeCnt: &closes,
				onPush: func(string, []byte) error {
					pushes.Add(1)
					return nil
				},
				onShell: func(command string) (string, int, error) {
					switch {
					case strings.Contains(command, "ACDB -> Sent VocProc Cal!") && strings.Contains(command, "test -x"):
						return "", 0, nil
					case strings.Contains(command, "VoLTE route session active on hw:0,4"):
						// First call (pre-launch check) and first poll return not ready; second poll ready.
						if readyPolls.Add(1) >= 3 {
							return "", 0, nil
						}
						return "", 1, nil
					case strings.Contains(command, "--voice-route-session --verbose"):
						return "", 0, nil
					case strings.Contains(command, "helper_stopped=1"),
						strings.Contains(command, "owned=0"),
						strings.Contains(command, "echo 0 > /sys/class/android_usb/f_audio/audio_enable"):
						return "", 0, nil
					default:
						return "", 0, nil
					}
				},
			}, nil
		}

		if err := application.startModuleVoiceRouteContext(context.Background(), application.runtimeDirectory()); err != nil {
			t.Fatalf("startModuleVoiceRouteContext failed: %v", err)
		}
		if opens.Load() != 1 || closes.Load() != 1 {
			t.Fatalf("start opens=%d closes=%d, want 1/1", opens.Load(), closes.Load())
		}
		if pushes.Load() != 0 {
			t.Fatalf("expected 0 pushes on prepared fast path, got %d", pushes.Load())
		}
		if !application.moduleVoiceRoute {
			t.Fatal("moduleVoiceRoute not set true after start")
		}

		if err := application.stopModuleVoiceRoute(application.runtimeDirectory()); err != nil {
			t.Fatalf("stopModuleVoiceRoute failed: %v", err)
		}
		if opens.Load() != 2 || closes.Load() != 2 {
			t.Fatalf("after stop opens=%d closes=%d, want 2/2", opens.Load(), closes.Load())
		}
		if application.moduleVoiceRoute {
			t.Fatal("moduleVoiceRoute still true after stop")
		}
	})

	t.Run("reconnects once on USB transport blip during audio_enable transition", func(t *testing.T) {
		dataDir := setupTestVoiceRuntimeDir(t)
		var opens, closes, readyPolls atomic.Int32
		application := &app{
			dataDir:              dataDir,
			moduleVoicePrepared:  true,
			adbReconnectDelay:    time.Millisecond,
			adbRouteStartTimeout: 2 * time.Second,
		}
		application.openADB = func() (adbRunner, error) {
			n := opens.Add(1)
			return &fakeADBClient{
				closeCnt: &closes,
				onShell: func(command string) (string, int, error) {
					switch {
					case strings.Contains(command, "ACDB -> Sent VocProc Cal!") && strings.Contains(command, "test -x"):
						return "", 0, nil
					case strings.Contains(command, "VoLTE route session active on hw:0,4"):
						poll := readyPolls.Add(1)
						if poll == 1 {
							return "", 1, nil
						}
						if poll == 2 && n == 1 {
							return "", 0, errors.New("USB ADB 读取：LIBUSB_ERROR_NO_DEVICE")
						}
						return "", 0, nil
					default:
						return "", 0, nil
					}
				},
			}, nil
		}

		if err := application.startModuleVoiceRouteContext(context.Background(), application.runtimeDirectory()); err != nil {
			t.Fatalf("expected reconnect recovery, got: %v", err)
		}
		if opens.Load() != 2 || closes.Load() != 2 {
			t.Fatalf("opens=%d closes=%d, want 2/2", opens.Load(), closes.Load())
		}
	})

	t.Run("falls back to full prepare when fast check detects missing runtime", func(t *testing.T) {
		dataDir := setupTestVoiceRuntimeDir(t)
		var opens, pushes, readyPolls atomic.Int32
		application := &app{
			dataDir:              dataDir,
			moduleVoicePrepared:  true,
			adbReconnectDelay:    time.Millisecond,
			adbRouteStartTimeout: 2 * time.Second,
		}
		application.openADB = func() (adbRunner, error) {
			opens.Add(1)
			return &fakeADBClient{
				onPush: func(string, []byte) error {
					pushes.Add(1)
					return nil
				},
				onShell: func(command string) (string, int, error) {
					switch {
					case strings.Contains(command, "ACDB -> Sent VocProc Cal!") && strings.Contains(command, "test -x"):
						return "", 1, nil
					case command == "id -u":
						return "0\n", 0, nil
					case command == "uname -r":
						return moduleVoiceKernel + "\n", 0, nil
					case strings.Contains(command, "VoLTE route session active on hw:0,4"):
						if readyPolls.Add(1) >= 2 {
							return "", 0, nil
						}
						return "", 1, nil
					default:
						return "", 0, nil
					}
				},
			}, nil
		}

		if err := application.startModuleVoiceRouteContext(context.Background(), application.runtimeDirectory()); err != nil {
			t.Fatalf("fallback prepare failed: %v", err)
		}
		if pushes.Load() != 3 {
			t.Fatalf("expected 3 pushed files on fallback prepare, got %d", pushes.Load())
		}
		if opens.Load() != 1 {
			t.Fatalf("expected single ADB handle across fallback prepare + start, got %d opens", opens.Load())
		}
		if !application.isModuleVoicePrepared() || !application.moduleVoiceRoute {
			t.Fatalf("prepared=%v route=%v, want true/true", application.isModuleVoicePrepared(), application.moduleVoiceRoute)
		}
	})

	t.Run("rolls back immediately when context is canceled during readiness poll", func(t *testing.T) {
		dataDir := setupTestVoiceRuntimeDir(t)
		var cleanupRan atomic.Bool
		pollEntered := make(chan struct{}, 1)
		application := &app{
			dataDir:              dataDir,
			moduleVoicePrepared:  true,
			adbReconnectDelay:    time.Millisecond,
			adbRouteStartTimeout: 5 * time.Second,
		}
		application.openADB = func() (adbRunner, error) {
			return &fakeADBClient{
				onShell: func(command string) (string, int, error) {
					switch {
					case strings.Contains(command, "ACDB -> Sent VocProc Cal!") && strings.Contains(command, "test -x"):
						return "", 0, nil
					case strings.Contains(command, "VoLTE route session active on hw:0,4"):
						select {
						case pollEntered <- struct{}{}:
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
			}, nil
		}

		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() {
			done <- application.startModuleVoiceRouteContext(ctx, application.runtimeDirectory())
		}()
		<-pollEntered
		cancel()

		err := <-done
		if !errors.Is(err, context.Canceled) {
			t.Fatalf("expected context.Canceled, got %v", err)
		}
		if !cleanupRan.Load() {
			t.Fatal("expected rollback cleanup on cancel")
		}
		if application.moduleVoiceRoute {
			t.Fatal("moduleVoiceRoute should remain false after canceled start")
		}
	})
}
