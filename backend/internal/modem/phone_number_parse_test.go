package modem

import (
	"encoding/hex"
	"errors"
	"strings"
	"testing"
	"time"
)

func TestParseCNUM(t *testing.T) {
	tests := []struct {
		name string
		resp string
		want string
	}{
		{
			name: "quoted tel field",
			resp: "\r\n+CNUM: \"My Number\",\"+8613800138000\",145\r\n\r\nOK\r\n",
			want: "+8613800138000",
		},
		{
			name: "quoted without plus",
			resp: "\r\n+CNUM: \"Own Number\",\"13800138000\",129\r\n\r\nOK\r\n",
			want: "13800138000",
		},
		{
			name: "multi line prefers first valid number",
			resp: "\r\n+CNUM: \"Own Number\",\"\",129\r\n+CNUM: \"Line 1\",\"+8613900139000\",145\r\n\r\nOK\r\n",
			want: "+8613900139000",
		},
		{
			name: "placeholder value ignored",
			resp: "\r\n+CNUM: \"Own Number\",\"FFFFFFFF\",129\r\n\r\nOK\r\n",
			want: "",
		},
		{
			name: "missing cnum line",
			resp: "\r\nOK\r\n",
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got := ParseCNUM(tt.resp)
			if got != tt.want {
				t.Fatalf("ParseCNUM()=%q want=%q", got, tt.want)
			}
		})
	}
}

func makeTestEFMSISDNRecord(alphaLen int, tonNpi byte, digits string) []byte {
	rec := make([]byte, alphaLen+14)
	for i := range rec {
		rec[i] = 0xFF
	}
	if digits == "" {
		return rec
	}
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
	return rec
}

func TestDecodeEFMSISDNRecord(t *testing.T) {
	tests := []struct {
		name string
		rec  []byte
		want string
	}{
		{
			name: "international with alpha prefix",
			rec:  makeTestEFMSISDNRecord(14, 0x91, "8613800138000"),
			want: "+8613800138000",
		},
		{
			name: "national without alpha prefix",
			rec:  makeTestEFMSISDNRecord(0, 0x81, "13800138000"),
			want: "13800138000",
		},
		{
			name: "odd digits with F nibble filler",
			rec:  makeTestEFMSISDNRecord(10, 0x91, "8613900139001"),
			want: "+8613900139001",
		},
		{
			name: "empty all FF record",
			rec:  makeTestEFMSISDNRecord(14, 0xFF, ""),
			want: "",
		},
		{
			name: "placeholder zeros ignored",
			rec:  makeTestEFMSISDNRecord(14, 0x81, "00000000000"),
			want: "",
		},
		{
			name: "too short record",
			rec:  []byte{0x07, 0x91, 0x68},
			want: "",
		},
		{
			name: "invalid length byte",
			rec: func() []byte {
				b := makeTestEFMSISDNRecord(0, 0x91, "8613800138000")
				b[0] = 0x01 // only TON, no digits
				return b
			}(),
			want: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := DecodeEFMSISDNRecord(tt.rec); got != tt.want {
				t.Fatalf("DecodeEFMSISDNRecord()=%q want=%q", got, tt.want)
			}
		})
	}
}

func TestParseEFMSISDNRecordMeta(t *testing.T) {
	// USIM FCP: 62 17 82 05 42 21 00 1C 02 83 02 6F 40 ...
	usimFCP, _ := hex.DecodeString("620D82054221001C0283026F40")
	recLen, numRec, ok := ParseEFMSISDNRecordMeta(usimFCP)
	if !ok || recLen != 28 || numRec != 2 {
		t.Fatalf("USIM FCP meta = (%d, %d, %v), want (28, 2, true)", recLen, numRec, ok)
	}

	// GSM 15-byte GET RESPONSE: file size 0x0038 (56), EF (0x04), linear fixed (0x01), recLen 0x1C (28)
	gsmMeta := []byte{0x00, 0x00, 0x00, 0x38, 0x6F, 0x40, 0x04, 0x00, 0x11, 0x00, 0x55, 0x01, 0x02, 0x01, 0x1C}
	recLen, numRec, ok = ParseEFMSISDNRecordMeta(gsmMeta)
	if !ok || recLen != 28 || numRec != 2 {
		t.Fatalf("GSM meta = (%d, %d, %v), want (28, 2, true)", recLen, numRec, ok)
	}

	if _, _, ok := ParseEFMSISDNRecordMeta([]byte{0x00, 0x01}); ok {
		t.Fatalf("short data should not parse")
	}
}

func TestQueryMSISDNByAT(t *testing.T) {
	t.Run("CNUM succeeds directly without CRSM", func(t *testing.T) {
		var cmds []string
		num, complete := QueryMSISDNByAT(func(cmd string, _ time.Duration) (string, error) {
			cmds = append(cmds, cmd)
			if cmd == "AT+CNUM" {
				return "\r\n+CNUM: \"Line 1\",\"+8613800138000\",145\r\nOK\r\n", nil
			}
			t.Fatalf("unexpected command %q", cmd)
			return "", nil
		})
		if !complete || num != "+8613800138000" {
			t.Fatalf("got (%q, %v), want (+8613800138000, true)", num, complete)
		}
		if len(cmds) != 1 {
			t.Fatalf("expected 1 AT command, got %v", cmds)
		}
	})

	t.Run("CNUM empty falls back to CRSM FCP and reads record 2", func(t *testing.T) {
		emptyRec := strings.ToUpper(hex.EncodeToString(makeTestEFMSISDNRecord(14, 0xFF, "")))
		validRec := strings.ToUpper(hex.EncodeToString(makeTestEFMSISDNRecord(14, 0x91, "8613900139000")))
		num, complete := QueryMSISDNByAT(func(cmd string, _ time.Duration) (string, error) {
			switch cmd {
			case "AT+CNUM":
				return "\r\nOK\r\n", nil
			case "AT+CRSM=192,28480,0,0,15":
				return "\r\n+CRSM: 144,0,\"620D82054221001C0283026F40\"\r\nOK\r\n", nil
			case "AT+CRSM=178,28480,1,4,28":
				return "\r\n+CRSM: 144,0,\"" + emptyRec + "\"\r\nOK\r\n", nil
			case "AT+CRSM=178,28480,2,4,28":
				return "\r\n+CRSM: 144,0,\"" + validRec + "\"\r\nOK\r\n", nil
			default:
				t.Fatalf("unexpected command %q", cmd)
				return "", nil
			}
		})
		if !complete || num != "+8613900139000" {
			t.Fatalf("got (%q, %v), want (+8613900139000, true)", num, complete)
		}
	})

	t.Run("CNUM error and GET RESPONSE error uses SW2 exact length retry", func(t *testing.T) {
		validRec := strings.ToUpper(hex.EncodeToString(makeTestEFMSISDNRecord(14, 0x91, "8613700137000")))
		num, complete := QueryMSISDNByAT(func(cmd string, _ time.Duration) (string, error) {
			switch cmd {
			case "AT+CNUM":
				return "\r\nERROR\r\n", nil
			case "AT+CRSM=192,28480,0,0,15":
				return "\r\nERROR\r\n", nil
			case "AT+CRSM=178,28480,1,4,0":
				return "\r\n+CRSM: 103,28\r\nOK\r\n", nil
			case "AT+CRSM=178,28480,1,4,28":
				return "\r\n+CRSM: 144,0,\"" + validRec + "\"\r\nOK\r\n", nil
			default:
				t.Fatalf("unexpected command %q", cmd)
				return "", nil
			}
		})
		if !complete || num != "+8613700137000" {
			t.Fatalf("got (%q, %v), want (+8613700137000, true)", num, complete)
		}
	})

	t.Run("CRSM 6A82 file not found stops immediately", func(t *testing.T) {
		calls := 0
		num, complete := QueryMSISDNByAT(func(cmd string, _ time.Duration) (string, error) {
			calls++
			if cmd == "AT+CNUM" {
				return "\r\nOK\r\n", nil
			}
			return "\r\n+CRSM: 106,130\r\nOK\r\n", nil
		})
		if !complete || num != "" {
			t.Fatalf("got (%q, %v), want (\"\", true)", num, complete)
		}
		if calls != 2 {
			t.Fatalf("expected 2 commands (CNUM + 1 CRSM), got %d", calls)
		}
	})

	t.Run("transport errors return complete=false", func(t *testing.T) {
		num, complete := QueryMSISDNByAT(func(cmd string, _ time.Duration) (string, error) {
			return "", errors.New("usb timeout")
		})
		if complete || num != "" {
			t.Fatalf("got (%q, %v), want (\"\", false)", num, complete)
		}
	})
}
