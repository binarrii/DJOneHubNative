//go:build darwin

package main

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"os/exec"
	"regexp"
	"strings"
	"time"
)

// 模块网卡的 IPv6 开关。
//
// 背景：模块通过 USB ECM 下发 RA，Mac 侧网卡会拿到公网 IPv6 地址并装上
// 一条全局 IPv6 默认路由。而家用 Wi-Fi 往往没有 IPv6 前缀（en0 只有
// fe80:: 链路本地），于是整个系统唯一的 IPv6 出口变成了 4G 模块——
// 任何走 IPv6 优先的应用（微信、部分 Electron 客户端）都会悄悄把长连接
// 建到模块上，持续消耗流量。IPv4 那边调服务顺序完全管不到它。
//
// 关掉模块服务的 IPv6 后模块网卡不再有全局地址，这些连接会自然断开并回落到
// IPv4，按 IPv4 默认路由走 Wi-Fi。

var (
	allServiceOrderLineRe = regexp.MustCompile(`(?m)^\((\d+|\*)\)\s*(.+)$`)
	serviceHardwarePortRe = regexp.MustCompile(`Hardware Port:\s*([^,]+)`)
	serviceDeviceRe       = regexp.MustCompile(`Device:\s*([^,\)]+)`)
	errAdminAuthCanceled  = errors.New("已取消管理员授权")
)

const ipv6OrderRestoredMarker = "DJONEHUB_ORDER_RESTORED=1"

// moduleIPv6Status 是 GET /api/module/ipv6 的返回体。
type moduleIPv6Status struct {
	Available bool     `json:"available"`
	Service   string   `json:"service"`
	Device    string   `json:"device"`
	Enabled   bool     `json:"enabled"`
	State     string   `json:"state,omitempty"`
	Addresses []string `json:"addresses"`
	Error     string   `json:"error,omitempty"`
}

// parseAllNetworkServiceNames 从 networksetup -listnetworkserviceorder 输出中
// 按原始顺序提取所有网络服务名称（包含 (*) 已停用服务，供 -ordernetworkservices 完整还原）。
func parseAllNetworkServiceNames(output string) []string {
	matches := allServiceOrderLineRe.FindAllStringSubmatch(output, -1)
	names := make([]string, 0, len(matches))
	for _, m := range matches {
		name := strings.TrimSpace(m[2])
		if name != "" {
			names = append(names, name)
		}
	}
	return names
}

// parseAllNetworkServices 解析 networksetup -listnetworkserviceorder 的全部服务（含 (*) 已停用服务）。
func parseAllNetworkServices(output, moduleProduct string) []networkService {
	var services []networkService
	trimmedProduct := strings.TrimSpace(moduleProduct)
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		if m := allServiceOrderLineRe.FindStringSubmatch(line); m != nil {
			name := strings.TrimSpace(m[2])
			if name != "" {
				services = append(services, networkService{Name: name})
			}
			continue
		}
		if len(services) == 0 || !strings.Contains(line, "Hardware Port:") {
			continue
		}
		last := &services[len(services)-1]
		if m := serviceHardwarePortRe.FindStringSubmatch(line); m != nil {
			last.Port = strings.TrimSpace(m[1])
		}
		if m := serviceDeviceRe.FindStringSubmatch(line); m != nil {
			last.Device = strings.TrimSpace(m[1])
			last.USB = isLikelyUSBNetService(last.Device)
		}
		if trimmedProduct != "" && last.Port != "" && strings.EqualFold(strings.TrimSpace(last.Port), trimmedProduct) {
			last.Module = true
		}
	}
	return services
}

func matchModuleNetworkService(services []networkService) (networkService, bool) {
	for _, s := range services {
		if s.Module {
			return s, true
		}
	}
	for _, s := range services {
		if strings.EqualFold(strings.TrimSpace(s.Name), "Baiwang") ||
			strings.EqualFold(strings.TrimSpace(s.Port), "Baiwang") {
			return s, true
		}
	}
	return networkService{}, false
}

// findModuleService 找出当前模块对应的网络服务（优先按 USB 产品名匹配，回退已知 Baiwang）。
func (a *app) findModuleService() (networkService, error) {
	usbDevice := a.currentUSBDevice()
	if usbDevice == nil {
		return networkService{}, errors.New("未检测到已连接的 4G 模块")
	}
	out, err := exec.Command("/usr/sbin/networksetup", "-listnetworkserviceorder").Output()
	if err != nil {
		return networkService{}, fmt.Errorf("networksetup: %v", err)
	}
	services := parseAllNetworkServices(string(out), usbDevice.Product)
	if svc, ok := matchModuleNetworkService(services); ok {
		return svc, nil
	}
	return networkService{}, errors.New("未找到 4G 模块对应的网络服务")
}

// parseIPv6Setting 从 networksetup -getinfo 的输出里读出 IPv6 配置状态。
// 输出跟随系统语言，同时兼容中英文以及 macOS -setv6LinkLocal 下的无 "IPv6:" 行格式。
func parseIPv6Setting(output string) (enabled bool, state string) {
	sawLinkLocalAddr := false
	for _, line := range strings.Split(output, "\n") {
		line = strings.TrimSpace(line)
		lowerLine := strings.ToLower(line)
		if strings.HasPrefix(lowerLine, "ipv6:") {
			state = strings.TrimSpace(line[len("ipv6:"):])
			lower := strings.ToLower(state)
			switch {
			case lower == "off",
				state == "关闭",
				strings.HasPrefix(lower, "link-local"),
				strings.HasPrefix(state, "仅本地链路"):
				return false, state
			case strings.HasPrefix(lower, "automatic"),
				strings.HasPrefix(lower, "manual"),
				strings.HasPrefix(state, "自动"),
				strings.HasPrefix(state, "手动"):
				return true, state
			}
			if state != "" {
				// 未知非空取值时保守认定「开」，避免误报为已关闭。
				return true, state
			}
			continue
		}
		if strings.HasPrefix(lowerLine, "ipv6 link local address:") {
			sawLinkLocalAddr = true
		}
	}
	if sawLinkLocalAddr {
		return false, "Link-local"
	}
	return false, ""
}

// parseGlobalIPv6Addresses 从 ifconfig 输出中提取真正的公网全局 IPv6 地址
// （过滤 fe80::/10 链路本地地址及 fc00::/7 ULA 私网地址）。
func parseGlobalIPv6Addresses(output string) []string {
	addrs := []string{}
	for _, line := range strings.Split(output, "\n") {
		fields := strings.Fields(line)
		if len(fields) < 2 || fields[0] != "inet6" {
			continue
		}
		addr, _, _ := strings.Cut(fields[1], "%")
		ip := net.ParseIP(addr)
		if ip != nil && ip.To4() == nil && ip.IsGlobalUnicast() && !ip.IsPrivate() && !ip.IsLinkLocalUnicast() {
			addrs = append(addrs, addr)
		}
	}
	return addrs
}

// globalIPv6Addresses 列出指定网卡上的全局公网 IPv6 地址。
func globalIPv6Addresses(device string) []string {
	if strings.TrimSpace(device) == "" {
		return []string{}
	}
	out, err := exec.Command("/sbin/ifconfig", device).Output()
	if err != nil {
		return []string{}
	}
	return parseGlobalIPv6Addresses(string(out))
}

// readModuleIPv6Status 组装当前状态。只读，不产生副作用。
func (a *app) readModuleIPv6Status() moduleIPv6Status {
	svc, err := a.findModuleService()
	if err != nil {
		return moduleIPv6Status{Available: false, Error: err.Error(), Addresses: []string{}}
	}
	status := moduleIPv6Status{Available: true, Service: svc.Name, Device: svc.Device, Addresses: []string{}}
	out, err := exec.Command("/usr/sbin/networksetup", "-getinfo", svc.Name).Output()
	if err != nil {
		status.Error = fmt.Sprintf("读取 IPv6 配置失败: %v", err)
		status.Addresses = globalIPv6Addresses(svc.Device)
		return status
	}
	status.Enabled, status.State = parseIPv6Setting(string(out))
	status.Addresses = globalIPv6Addresses(svc.Device)
	return status
}

// buildSetModuleIPv6Command 生成单次提权原子执行的 POSIX sh 脚本：
// 严格 set -eu，若切换 IPv6 引起服务顺序变动则在同一提权会话内按原始全量顺序还原。
func buildSetModuleIPv6Command(serviceName string, enabled bool, beforeNames []string) string {
	flag := "-setv6off"
	if enabled {
		flag = "-setv6automatic"
	}
	setCmd := "/usr/sbin/networksetup " + shellQuote(flag) + " " + shellQuote(serviceName)
	if len(beforeNames) < 2 {
		return "set -eu\n" + setCmd
	}
	quoted := make([]string, 0, len(beforeNames))
	for _, name := range beforeNames {
		quoted = append(quoted, shellQuote(name))
	}
	lines := []string{
		"set -eu",
		"before=$(/usr/sbin/networksetup -listnetworkserviceorder)",
		setCmd,
		"after=$(/usr/sbin/networksetup -listnetworkserviceorder)",
		`if [ "$before" != "$after" ]; then`,
		"  /usr/sbin/networksetup -ordernetworkservices " + strings.Join(quoted, " "),
		`  echo "` + ipv6OrderRestoredMarker + `"`,
		"fi",
	}
	return strings.Join(lines, "\n")
}

// runPrivilegedShell 以管理员权限执行一段 POSIX shell 命令，返回其输出。
func runPrivilegedShell(ctx context.Context, command string) (string, error) {
	b64 := base64.StdEncoding.EncodeToString([]byte(command))
	script := fmt.Sprintf("do shell script \"echo %s | base64 -d | sh\" with administrator privileges", b64)
	out, err := exec.CommandContext(ctx, "osascript", "-e", script).CombinedOutput()
	if err != nil {
		detail := strings.TrimSpace(string(out))
		if detail == "" {
			detail = err.Error()
		}
		if strings.Contains(strings.ToLower(detail), "user canceled") || strings.Contains(detail, "-128") {
			return "", errAdminAuthCanceled
		}
		return "", fmt.Errorf("执行失败: %s", detail)
	}
	return string(out), nil
}

// GET /api/module/ipv6：查询模块网卡的 IPv6 开关状态
func (a *app) moduleIPv6StatusAPI(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, a.readModuleIPv6Status())
}

// POST /api/module/ipv6：开启/关闭模块网卡的 IPv6（需要管理员授权）
func (a *app) setModuleIPv6API(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Enabled *bool `json:"enabled"`
	}
	if !decodeJSON(w, r, &body) {
		return
	}
	if body.Enabled == nil {
		writeError(w, http.StatusBadRequest, "缺少 enabled 字段")
		return
	}
	svc, err := a.findModuleService()
	if err != nil {
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}

	// 记录操作前的全量服务顺序（含 (*) 已停用服务），用于单次提权内原子兜底还原。
	beforeOrderOut, _ := exec.Command("/usr/sbin/networksetup", "-listnetworkserviceorder").Output()
	beforeNames := parseAllNetworkServiceNames(string(beforeOrderOut))

	command := buildSetModuleIPv6Command(svc.Name, *body.Enabled, beforeNames)
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Minute)
	defer cancel()

	out, err := runPrivilegedShell(ctx, command)
	if err != nil {
		if errors.Is(err, errAdminAuthCanceled) {
			writeError(w, http.StatusBadRequest, errAdminAuthCanceled.Error())
			return
		}
		writeError(w, http.StatusBadGateway, err.Error())
		return
	}

	orderRestored := strings.Contains(out, ipv6OrderRestoredMarker)
	status := a.readModuleIPv6Status()
	if !status.Available || status.Enabled != *body.Enabled {
		writeError(w, http.StatusBadGateway, "模块 IPv6 状态未生效，请重试")
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"ok":             true,
		"enabled":        status.Enabled,
		"service":        status.Service,
		"addresses":      status.Addresses,
		"order_restored": orderRestored,
	})
}
