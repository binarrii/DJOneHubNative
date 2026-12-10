//go:build darwin

package main

import (
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"testing"
)

func TestParseIPv6Setting(t *testing.T) {
	cases := []struct {
		name    string
		input   string
		enabled bool
		state   string
	}{
		{
			name: "automatic（模块默认状态，RA 下发地址）",
			input: "Manual Configuration\nIP address: 192.168.225.22\nSubnet mask: 255.255.255.0\n" +
				"Router: 192.168.225.1\nIPv6: Automatic\nIPv6 IP address: none\nIPv6 Router: none\n",
			enabled: true,
			state:   "Automatic",
		},
		{
			name:    "已关闭",
			input:   "Manual Configuration\nIP address: 192.168.225.22\nIPv6: Off\n",
			enabled: false,
			state:   "Off",
		},
		{
			name:    "手动配置的静态 IPv6",
			input:   "Manual Configuration\nIPv6: Manual\nIPv6 IP address: 240e:478::1\n",
			enabled: true,
			state:   "Manual",
		},
		{
			name:    "合成输出：仅链路本地（不路由公网 IPv6）",
			input:   "IPv6: Link-local only\n",
			enabled: false,
			state:   "Link-local only",
		},
		{
			name: "真实 macOS -setv6LinkLocal 输出（无 IPv6 行，仅 IPv6 Link Local Address）",
			input: "DHCP Configuration\nIP address: 192.168.225.22\nSubnet mask: 255.255.255.0\n" +
				"Router: 192.168.225.1\nIPv6 Link Local Address: none\n",
			enabled: false,
			state:   "Link-local",
		},
		{
			name:    "中文界面关闭",
			input:   "手动配置\nIPv6: 关闭\n",
			enabled: false,
			state:   "关闭",
		},
		{
			name:    "中文界面仅本地链路",
			input:   "DHCP 配置\nIPv6: 仅本地链路\n",
			enabled: false,
			state:   "仅本地链路",
		},
		{
			name:    "没有 IPv6 字段时按关闭处理",
			input:   "Manual Configuration\nIP address: 10.0.0.2\n",
			enabled: false,
			state:   "",
		},
		{
			name:    "未知取值保守认为开启",
			input:   "IPv6: SomethingNew\n",
			enabled: true,
			state:   "SomethingNew",
		},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			enabled, state := parseIPv6Setting(c.input)
			if enabled != c.enabled || state != c.state {
				t.Fatalf("parseIPv6Setting() = (%v, %q), want (%v, %q)", enabled, state, c.enabled, c.state)
			}
		})
	}
}

func TestParseGlobalIPv6Addresses(t *testing.T) {
	ifconfigOut := `en13: flags=8863<UP,BROADCAST,SMART,RUNNING,SIMPLEX,MULTICAST> mtu 1500
	options=404<VLAN_MTU,CHANNEL_IO>
	ether 02:50:f3:00:00:00
	inet6 fe80::1%en13 prefixlen 64 secured scopeid 0x11
	inet6 fd07:1234::1 prefixlen 64 autoconf secured
	inet6 fc00::42 prefixlen 64 autoconf
	inet6 ::1 prefixlen 128
	inet6 240e:471:c30:6ad4::20 prefixlen 64 autoconf secured
	inet6 2409:8a00:1234:5678::9%en13 prefixlen 64 autoconf temporary
	inet 192.168.225.22 netmask 0xffffff00 broadcast 192.168.225.255
	status: active
`
	got := parseGlobalIPv6Addresses(ifconfigOut)
	want := []string{"240e:471:c30:6ad4::20", "2409:8a00:1234:5678::9"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseGlobalIPv6Addresses() = %#v, want %#v", got, want)
	}

	empty := parseGlobalIPv6Addresses("en13: flags=8863<UP>\n\tinet6 fe80::1%en13 prefixlen 64\n\tinet6 fd07:1234::1 prefixlen 64\n")
	if empty == nil || len(empty) != 0 {
		t.Fatalf("expected non-nil empty slice, got %#v", empty)
	}
}

func TestParseAllNetworkServiceNamesIncludesDisabledServices(t *testing.T) {
	output := `An asterisk (*) denotes that a network service is disabled.
(1) Wi-Fi
(Hardware Port: Wi-Fi, Device: en0)

(*) Disabled Service
(Hardware Port: Thunderbolt Bridge, Device: bridge0)

(2) Baiwang
(Hardware Port: Baiwang, Device: en13)

(3) USB 10/100/1000 LAN
(Hardware Port: USB 10/100/1000 LAN, Device: en7)
`
	got := parseAllNetworkServiceNames(output)
	want := []string{"Wi-Fi", "Disabled Service", "Baiwang", "USB 10/100/1000 LAN"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("parseAllNetworkServiceNames() = %#v, want %#v", got, want)
	}

	services := parseAllNetworkServices(output, "Quectel")
	svc, ok := matchModuleNetworkService(services)
	if !ok || svc.Name != "Baiwang" || svc.Device != "en13" {
		t.Fatalf("matchModuleNetworkService() = (%#v, %v), want Baiwang/en13", svc, ok)
	}
}

func TestBuildSetModuleIPv6Command(t *testing.T) {
	before := []string{"Wi-Fi", "Disabled Service", "Bob's Modem", "Baiwang"}
	cmd := buildSetModuleIPv6Command("Baiwang", false, before)

	if !strings.HasPrefix(cmd, "set -eu\n") {
		t.Fatalf("command must start with set -eu, got:\n%s", cmd)
	}
	if strings.Contains(cmd, "|| true") {
		t.Fatalf("command must not swallow errors with || true, got:\n%s", cmd)
	}
	for _, wantSubstr := range []string{
		"before=$(/usr/sbin/networksetup -listnetworkserviceorder)",
		"/usr/sbin/networksetup '-setv6off' 'Baiwang'",
		"after=$(/usr/sbin/networksetup -listnetworkserviceorder)",
		`if [ "$before" != "$after" ]; then`,
		"/usr/sbin/networksetup -ordernetworkservices 'Wi-Fi' 'Disabled Service' 'Bob'\\''s Modem' 'Baiwang'",
		`echo "DJONEHUB_ORDER_RESTORED=1"`,
	} {
		if !strings.Contains(cmd, wantSubstr) {
			t.Fatalf("command missing %q:\n%s", wantSubstr, cmd)
		}
	}

	simple := buildSetModuleIPv6Command("Baiwang", true, []string{"Baiwang"})
	if !strings.HasPrefix(simple, "set -eu\n") {
		t.Fatalf("simple command must start with set -eu, got:\n%s", simple)
	}
	if !strings.Contains(simple, "/usr/sbin/networksetup '-setv6automatic' 'Baiwang'") {
		t.Fatalf("simple command missing -setv6automatic:\n%s", simple)
	}
	if strings.Contains(simple, "-ordernetworkservices") || strings.Contains(simple, "|| true") {
		t.Fatalf("simple command should not include order restore or || true:\n%s", simple)
	}
}

func TestFindModuleServiceReturnsErrorWithoutUSBDevice(t *testing.T) {
	dir := t.TempDir()
	if err := os.WriteFile(filepath.Join(dir, "ioreg"), []byte("#!/bin/sh\nexit 0\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir+string(os.PathListSeparator)+os.Getenv("PATH"))

	application := &app{}
	_, err := application.findModuleService()
	if err == nil || !strings.Contains(err.Error(), "未检测到已连接的 4G 模块") {
		t.Fatalf("findModuleService() err = %v, want 未检测到已连接的 4G 模块", err)
	}
}
