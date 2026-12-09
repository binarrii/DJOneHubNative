package main

import (
	"bytes"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/iniwex5/vohive/internal/modem"
)

func buildEFMSISDNTestHex(alphaLen int, tonNpi byte, digits string) string {
	rec := make([]byte, alphaLen+14)
	for i := range rec {
		rec[i] = 0xFF
	}
	if digits != "" {
		bcd := make([]byte, 0, (len(digits)+1)/2)
		for i := 0; i < len(digits); i += 2 {
			low := byte(digits[i] - '0')
			high := byte(0x0F)
			if i+1 < len(digits) {
				high = byte(digits[i+1] - '0')
			}
			bcd = append(bcd, (high<<4)|low)
		}
		tail := rec[alphaLen:]
		tail[0] = byte(1 + len(bcd))
		tail[1] = tonNpi
		copy(tail[2:], bcd)
	}
	return strings.ToUpper(hex.EncodeToString(rec))
}

func TestEnrichStatusMSISDN_SIMPriorityAndSingleProbe(t *testing.T) {
	cnumCalls := 0
	a := &app{
		profileNotesPath: filepath.Join(t.TempDir(), "profile-notes.json"),
		profileNotes: map[string]profileNote{
			"89860123456789012345": {Label: "主力卡", Phone: "+8613999999999"},
		},
		profileNotesLoaded: true,
		atCommandHook: func(cmd string, _ time.Duration) (string, error) {
			if cmd == "AT+CNUM" {
				cnumCalls++
				return "\r\n+CNUM: \"Line 1\",\"+8613800138000\",145\r\nOK\r\n", nil
			}
			t.Fatalf("unexpected AT command: %s", cmd)
			return "", nil
		},
	}

	for i := 0; i < 5; i++ {
		st := modem.DeviceStatus{
			SimInserted: true,
			ICCID:       "89860123456789012345",
			IMSI:        "460011234567890",
		}
		a.enrichStatusMSISDN(&st)
		if st.MSISDN != "+8613800138000" || st.MSISDNSource != msisdnSourceSIM {
			t.Fatalf("poll %d: got (%q, %q), want (+8613800138000, sim)", i, st.MSISDN, st.MSISDNSource)
		}
	}
	if cnumCalls != 1 {
		t.Fatalf("expected AT+CNUM to be called once across 5 polls, got %d", cnumCalls)
	}
}

func TestEnrichStatusMSISDN_CRSMFallbackWhenCNUMEmpty(t *testing.T) {
	recHex := buildEFMSISDNTestHex(14, 0x91, "8613700137000")
	a := &app{
		profileNotesPath:   filepath.Join(t.TempDir(), "profile-notes.json"),
		profileNotes:       map[string]profileNote{},
		profileNotesLoaded: true,
		atCommandHook: func(cmd string, _ time.Duration) (string, error) {
			switch cmd {
			case "AT+CNUM":
				return "\r\nOK\r\n", nil
			case "AT+CRSM=192,28480,0,0,15":
				return "\r\n+CRSM: 144,0,\"620D82054221001C0283026F40\"\r\nOK\r\n", nil
			case "AT+CRSM=178,28480,1,4,28":
				return "\r\n+CRSM: 144,0,\"" + recHex + "\"\r\nOK\r\n", nil
			default:
				t.Fatalf("unexpected AT command: %s", cmd)
				return "", nil
			}
		},
	}

	st := modem.DeviceStatus{
		SimInserted: true,
		ICCID:       "89860123456789012345",
		IMSI:        "460011234567890",
	}
	a.enrichStatusMSISDN(&st)
	if st.MSISDN != "+8613700137000" || st.MSISDNSource != msisdnSourceSIM {
		t.Fatalf("got (%q, %q), want (+8613700137000, sim)", st.MSISDN, st.MSISDNSource)
	}
}

func TestEnrichStatusMSISDN_LocalAndModuleNoteFallbackAndLiveEdit(t *testing.T) {
	encodedNote, err := encodeModuleProfileNote(moduleProfileNote{
		ICCID: "8986012345678901234",
		Label: "流量卡",
		Phone: "+8613600136000",
		Tags:  "副卡",
	})
	if err != nil {
		t.Fatalf("encodeModuleProfileNote: %v", err)
	}

	cpbrCalls := 0
	a := &app{
		profileNotesPath:   filepath.Join(t.TempDir(), "profile-notes.json"),
		profileNotes:       map[string]profileNote{},
		profileNotesLoaded: true,
		atCommandHook: func(cmd string, _ time.Duration) (string, error) {
			switch cmd {
			case "AT+CNUM":
				return "\r\nOK\r\n", nil
			case "AT+CRSM=192,28480,0,0,15":
				return "\r\n+CRSM: 106,130\r\nOK\r\n", nil
			case `AT+CPBS="ME"`:
				return "\r\nOK\r\n", nil
			case `AT+CPBS?`:
				return "\r\n+CPBS: \"ME\",1,100\r\nOK\r\n", nil
			case "AT+CPBR=1,100":
				cpbrCalls++
				return fmt.Sprintf("\r\n+CPBR: 1,\"00000000000\",129,\"%s\"\r\nOK\r\n", encodedNote), nil
			default:
				t.Fatalf("unexpected AT command: %s", cmd)
				return "", nil
			}
		},
	}

	// Trailing 'F' on AT+QCCID should still match 19-digit ICCID in module notes
	st := modem.DeviceStatus{
		SimInserted: true,
		ICCID:       "8986012345678901234F",
		IMSI:        "460011234567890",
	}
	a.enrichStatusMSISDN(&st)
	if st.MSISDN != "+8613600136000" || st.MSISDNSource != msisdnSourceModuleNote {
		t.Fatalf("module fallback: got (%q, %q), want (+8613600136000, module_note)", st.MSISDN, st.MSISDNSource)
	}

	// Second poll must reuse module cache without another AT+CPBR
	st2 := modem.DeviceStatus{
		SimInserted: true,
		ICCID:       "8986012345678901234F",
		IMSI:        "460011234567890",
	}
	a.enrichStatusMSISDN(&st2)
	if st2.MSISDN != "+8613600136000" || st2.MSISDNSource != msisdnSourceModuleNote {
		t.Fatalf("cached module fallback: got (%q, %q)", st2.MSISDN, st2.MSISDNSource)
	}
	if cpbrCalls != 1 {
		t.Fatalf("expected 1 AT+CPBR call, got %d", cpbrCalls)
	}

	// Save a local note via HTTP handler -> takes precedence immediately
	body, _ := json.Marshal(map[string]string{
		"iccid": "8986012345678901234",
		"label": "流量卡",
		"phone": "+8613500135000",
		"tags":  "副卡",
	})
	req := httptest.NewRequest(http.MethodPut, "/api/esim/notes", bytes.NewReader(body))
	rec := httptest.NewRecorder()
	a.saveESIMNote(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("saveESIMNote status=%d body=%s", rec.Code, rec.Body.String())
	}

	st3 := modem.DeviceStatus{
		SimInserted: true,
		ICCID:       "8986012345678901234F",
		IMSI:        "460011234567890",
	}
	a.enrichStatusMSISDN(&st3)
	if st3.MSISDN != "+8613500135000" || st3.MSISDNSource != msisdnSourceLocalNote {
		t.Fatalf("local override after save: got (%q, %q), want (+8613500135000, local_note)", st3.MSISDN, st3.MSISDNSource)
	}

	// Clear local note and module cached phone -> empty
	clearBody, _ := json.Marshal(map[string]string{
		"iccid": "8986012345678901234",
		"label": "流量卡",
		"phone": "",
		"tags":  "副卡",
	})
	reqClear := httptest.NewRequest(http.MethodPut, "/api/esim/notes", bytes.NewReader(clearBody))
	recClear := httptest.NewRecorder()
	a.saveESIMNote(recClear, reqClear)
	if recClear.Code != http.StatusOK {
		t.Fatalf("clear local note status=%d", recClear.Code)
	}
	a.updateCachedModuleNotePhone("8986012345678901234", "")

	st4 := modem.DeviceStatus{
		SimInserted: true,
		ICCID:       "8986012345678901234F",
		IMSI:        "460011234567890",
	}
	a.enrichStatusMSISDN(&st4)
	if st4.MSISDN != "" || st4.MSISDNSource != "" {
		t.Fatalf("after clear: got (%q, %q), want empty", st4.MSISDN, st4.MSISDNSource)
	}
}

func TestEnrichStatusMSISDN_SkipsModuleProbeDuringCallOrESIMOp(t *testing.T) {
	t.Run("active eSIM operation skips AT probes", func(t *testing.T) {
		called := 0
		a := &app{
			profileNotesPath:   filepath.Join(t.TempDir(), "profile-notes.json"),
			profileNotes:       map[string]profileNote{},
			profileNotesLoaded: true,
			atCommandHook: func(cmd string, _ time.Duration) (string, error) {
				called++
				return "\r\nOK\r\n", nil
			},
		}
		a.beginESIMOperation("download_profile", "downloading", "898601")

		st := modem.DeviceStatus{
			SimInserted: true,
			ICCID:       "89860123456789012345",
			IMSI:        "460011234567890",
		}
		a.enrichStatusMSISDN(&st)
		if called != 0 {
			t.Fatalf("expected 0 AT commands during active eSIM op, got %d", called)
		}
	})

	t.Run("active call skips ME phonebook probe", func(t *testing.T) {
		sawCPBS := false
		a := &app{
			profileNotesPath:   filepath.Join(t.TempDir(), "profile-notes.json"),
			profileNotes:       map[string]profileNote{},
			profileNotesLoaded: true,
			atCommandHook: func(cmd string, _ time.Duration) (string, error) {
				if strings.HasPrefix(cmd, "AT+CPBS") {
					sawCPBS = true
				}
				if cmd == "AT+CRSM=192,28480,0,0,15" {
					return "\r\n+CRSM: 106,130\r\nOK\r\n", nil
				}
				return "\r\nOK\r\n", nil
			},
		}
		a.beginCall("out", "10086")
		defer a.endCall()

		st := modem.DeviceStatus{
			SimInserted: true,
			ICCID:       "89860123456789012345",
			IMSI:        "460011234567890",
		}
		a.enrichStatusMSISDN(&st)
		if sawCPBS {
			t.Fatalf("expected AT+CPBS to be skipped while call session is active")
		}
	})
}
