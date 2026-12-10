import SwiftUI

/// 首页：模块状态总览（紧凑排版，数据来自共享缓存 DashboardStore）
struct HomeView: View {
    @EnvironmentObject private var backend: BackendProcess
    @EnvironmentObject private var store: DashboardStore
    @EnvironmentObject private var smsStore: SMSStore
    @EnvironmentObject private var cliIntegration: CLIIntegrationManager
    @Environment(\.colorScheme) private var colorScheme

    @State private var showingRebootConfirm = false
    @State private var editingPhoneTarget: PhoneNumberEditTarget?
    @State private var copiedValue: String?
    @State private var draggedService: Int?
    @State private var showNotifyDeniedAlert = false
    @State private var autoLaunchEnabled = false
    @AppStorage("silentLaunch") private var silentLaunchEnabled = false
    @AppStorage(MenuBarDisplayOptions.showSignalKey) private var menuBarShowSignal = false
    @AppStorage(MenuBarDisplayOptions.showDownloadKey) private var menuBarShowDownload = false
    @AppStorage(MenuBarDisplayOptions.showUploadKey) private var menuBarShowUpload = false

    private var status: DeviceStatus? { store.status }
    private var health: HealthStatus? { store.health }
    private var traffic: TrafficSnapshot? { store.traffic }

    var body: some View {
        ScrollView {
            VStack(alignment: .leading, spacing: 12) {
                if cliIntegration.cliUpdateAvailable {
                    cliUpdateNotice
                }

                switch backend.state {
                case .running:
                    if status != nil {
                        overviewBar
                        deviceCard
                        WaterfallLayout(minColumnWidth: 320, spacing: 12) {
                            trafficCard
                            launchOptionsCard
                            smsCard
                            priorityCard
                        }
                    } else if store.statusStale {
                        VStack(spacing: 10) {
                            Image(systemName: "exclamationmark.triangle.fill")
                                .font(.system(size: 34)).foregroundStyle(.orange)
                            Text("模块状态获取失败").font(.headline)
                            Text("请确认模块已连接，然后重试。").font(.callout).foregroundStyle(.secondary)
                            Button("重试") {
                                store.refresh()
                            }
                            .buttonStyle(.borderedProminent)
                        }
                        .frame(maxWidth: .infinity)
                        .padding(.vertical, 40)
                    } else {
                        HStack(spacing: 10) {
                            ProgressView().controlSize(.small)
                            Text("读取模块状态…").foregroundStyle(.secondary)
                        }
                        .frame(maxWidth: .infinity)
                        .padding(.vertical, 60)
                    }
                case .starting:
                    VStack(spacing: 10) {
                        ProgressView().controlSize(.small)
                        Text("正在启动服务…").foregroundStyle(.secondary)
                    }
                    .frame(maxWidth: .infinity)
                    .padding(.vertical, 60)
                case .stopped:
                    VStack(spacing: 10) {
                        Image(systemName: "power").font(.system(size: 34)).foregroundStyle(.tertiary)
                        Text("服务未运行").font(.headline)
                        Text("请退出并重新打开应用").font(.callout).foregroundStyle(.secondary)
                    }
                    .frame(maxWidth: .infinity)
                    .padding(.vertical, 60)
                case .failed(let reason):
                    VStack(spacing: 10) {
                        Image(systemName: "exclamationmark.triangle.fill")
                            .font(.system(size: 34)).foregroundStyle(.orange)
                        Text("服务启动失败").font(.headline)
                        Text(reason)
                            .font(.callout).foregroundStyle(.secondary)
                            .multilineTextAlignment(.center)
                        Button("重试") {
                            backend.start()
                        }
                        .buttonStyle(.borderedProminent)
                    }
                    .frame(maxWidth: .infinity)
                    .padding(.vertical, 40)
                }
            }
            .padding(16)
            .frame(maxWidth: 780)
            .frame(maxWidth: .infinity)
        }
        .scrollIndicators(.visible)
        .overlay(alignment: .bottomTrailing) {
            if let toast = store.toast {
                ToastBubble(toast: toast) {
                    store.toast = nil
                }
                .onHover { hovering in
                    if hovering {
                        store.extendToast()
                    }
                }
                .padding(16)
                .transition(.move(edge: .bottom).combined(with: .opacity))
            }
        }
        .animation(.easeInOut(duration: 0.25), value: store.callStatus)
        .animation(.easeInOut(duration: 0.25), value: store.toast)
        .onAppear {
            store.loadServices()
            if !store.moduleIPv6Loaded {
                store.loadModuleIPv6()
            }
            autoLaunchEnabled = AutoLaunch.isEnabled
        }
        .onReceive(NotificationCenter.default.publisher(for: AutoLaunch.didChangeNotification)) { _ in
            autoLaunchEnabled = AutoLaunch.isEnabled
        }
        .confirmationDialog("重启模块？", isPresented: $showingRebootConfirm, titleVisibility: .visible) {
            Button("重启（AT+CFUN=1,1）", role: .destructive) { store.reboot() }
            Button("取消", role: .cancel) {}
        } message: {
            Text("模块重启会导致网络临时中断，正在进行的下载或写入操作会被打断。")
        }
        .sheet(item: $editingPhoneTarget) { target in
            PhoneNumberNoteSheet(iccid: target.iccid, imsi: target.imsi) {
                store.refresh()
            }
        }
    }

    // MARK: - 顶部概览条

    private var cliUpdateNotice: some View {
        HStack(alignment: .top, spacing: 12) {
            Image(systemName: "arrow.down.circle.fill")
                .font(.title3)
                .foregroundStyle(.orange)
                .accessibilityHidden(true)

            VStack(alignment: .leading, spacing: 3) {
                Text("CLI 需要同步")
                    .font(.callout.weight(.semibold))
                Text("已安装 \(cliIntegration.installedCLIVersionText ?? "未知版本")，当前 App 内置 \(cliIntegration.bundledCLIVersionText)。同步后 AI 将使用与 App 配套的命令行工具。")
                    .font(.caption)
                    .foregroundStyle(Color.primary.opacity(0.7))
                    .fixedSize(horizontal: false, vertical: true)
            }
            .accessibilityElement(children: .combine)

            Spacer(minLength: 8)

            Button("前往同步") {
                MainWindowRequestCenter.shared.requestOpen(destination: .ai)
            }
            .controlSize(.small)
        }
        .padding(12)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(
            RoundedRectangle(cornerRadius: 10)
                .fill(Color.orange.opacity(colorScheme == .dark ? 0.12 : 0.08)))
        .overlay(
            RoundedRectangle(cornerRadius: 10)
                .stroke(Color.orange.opacity(0.35), lineWidth: 1))
    }

    private var overviewBar: some View {
        HStack(spacing: 14) {
            if let detail = status?.hardwareStatus, !detail.isEmpty {
                VStack(alignment: .leading, spacing: 3) {
                    Text("未检测到模块").font(.headline)
                    Text(detail)
                        .font(.caption).foregroundStyle(.secondary)
                        .lineLimit(2)
                }
                Spacer()
            } else {
                VStack(alignment: .leading, spacing: 3) {
                    Text(status?.operatorName ?? "-")
                        .font(.headline)
                    Text("\(status?.regStatusText ?? "-") · 更新于 \(store.lastUpdated?.formatted(date: .omitted, time: .standard) ?? "-")")
                        .font(.caption).foregroundStyle(.secondary)
                }
                Spacer()

                if store.statusStale {
                    Text("数据已过期")
                        .font(.caption.bold())
                        .padding(.horizontal, 6).padding(.vertical, 2)
                        .background(Capsule().fill(Color.orange.opacity(0.15)))
                        .foregroundStyle(.orange)
                }

                if let dbm = status?.signalDbm {
                    HStack(spacing: 6) {
                        signalBars(dbm: dbm)
                        Text("\(dbm) dBm").font(.callout.monospacedDigit())
                    }
                }

                if let mode = status?.networkMode, !mode.isEmpty {
                    Text(mode)
                        .font(.caption.bold())
                        .padding(.horizontal, 8).padding(.vertical, 3)
                        .background(Capsule().fill(Color.accentColor.opacity(0.15)))
                        .foregroundStyle(Color.accentColor)
                }

                HStack(spacing: 5) {
                    Circle()
                        .fill(status?.simInserted == true ? Color.green : Color.orange)
                        .frame(width: 7, height: 7)
                    Text(status?.simInserted == true ? "SIM 已插入" : "SIM 未插入")
                        .font(.caption)
                }
                .foregroundStyle(.secondary)

                Button("重启模块") {
                    showingRebootConfirm = true
                }
                .controlSize(.small)
                .disabled(store.busy || store.networkRecovering)
            }
        }
        .padding(12)
        .background(RoundedRectangle(cornerRadius: 10).fill(
            colorScheme == .dark
                ? Color(nsColor: .controlBackgroundColor)
                : Color.accentColor.opacity(0.06)))
        .overlay(RoundedRectangle(cornerRadius: 10).stroke(Color(nsColor: .separatorColor), lineWidth: 1))
    }

    // MARK: - 设备信息

    private var deviceCard: some View {
        VStack(alignment: .leading, spacing: 10) {
            sectionTitle("设备信息")
            LazyVGrid(columns: [GridItem(.flexible(), spacing: 16), GridItem(.flexible(), spacing: 16)], spacing: 6) {
                row("IMEI", status?.imei ?? "-")
                row("固件", status?.firmware ?? "-")
                phoneNumberRow
                row("ICCID", status?.iccid ?? "-")
                row("IMSI", status?.imsi ?? "-")
                row("AT 端口", health?.port ?? "-")
                row("eSIM 管理", health?.esimAvailable == true ? "可用" : "不可用")
            }
        }
        .padding(14)
        .frame(maxWidth: .infinity, alignment: .topLeading)
        .background(RoundedRectangle(cornerRadius: 10).fill(Color(nsColor: .controlBackgroundColor)))
        .overlay(RoundedRectangle(cornerRadius: 10).stroke(Color(nsColor: .separatorColor), lineWidth: 1))
    }

    private var phoneNumberRow: some View {
        let iccid = status?.iccid?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        let imsi = status?.imsi?.trimmingCharacters(in: .whitespacesAndNewlines)
        let msisdn = status?.msisdn?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        let simInserted = status?.simInserted == true
        let source = status?.msisdnSource
        let formatted = PhoneNumberFormatter.shared.format(msisdn, imsi: imsi, iccid: iccid)
        let copyToken = "msisdn:\(msisdn)"

        return HStack(alignment: .firstTextBaseline, spacing: 8) {
            Text("本机号码")
                .foregroundStyle(.secondary)
                .frame(width: 60, alignment: .leading)

            if !simInserted {
                Text("-")
                    .foregroundStyle(.secondary)
                    .frame(maxWidth: .infinity, alignment: .leading)
            } else if !msisdn.isEmpty {
                HStack(alignment: .center, spacing: 6) {
                    Button {
                        copyValue(formatted.compactE164, feedbackKey: copyToken)
                    } label: {
                        Text(copiedValue == copyToken ? "已复制 ✓" : formatted.displayInternational)
                            .foregroundStyle(copiedValue == copyToken ? Color.green : Color.primary)
                            .lineLimit(1)
                            .truncationMode(.middle)
                            .contentShape(Rectangle())
                    }
                    .buttonStyle(.plain)
                    .help(formatted.isRecognized
                          ? "点击复制 \(formatted.compactE164)（右键可选其他格式）"
                          : "点击复制本机号码")
                    .accessibilityLabel("本机号码 \(formatted.displayInternational)")
                    .accessibilityHint("点击复制国际号码")
                    .contextMenu {
                        Button("复制国际号码（\(formatted.compactE164)）") {
                            copyValue(formatted.compactE164, feedbackKey: copyToken)
                        }
                        if let national = formatted.compactNational, national != formatted.compactE164 {
                            Button("复制本地号码（\(national)）") {
                                copyValue(national, feedbackKey: copyToken)
                            }
                        }
                        if formatted.displayInternational != formatted.compactE164 {
                            Button("复制展示格式（\(formatted.displayInternational)）") {
                                copyValue(formatted.displayInternational, feedbackKey: copyToken)
                            }
                        }
                    }

                    if let badge = msisdnSourceBadge(source) {
                        Text(badge.title)
                            .font(.caption2)
                            .padding(.horizontal, 5)
                            .padding(.vertical, 1)
                            .background(Capsule().fill(badge.background))
                            .foregroundStyle(badge.foreground)
                            .fixedSize()
                            .help(badge.help)
                    }

                    if source != "sim", !iccid.isEmpty {
                        Button {
                            editingPhoneTarget = PhoneNumberEditTarget(iccid: iccid, imsi: imsi)
                        } label: {
                            Image(systemName: "pencil")
                                .font(.caption)
                                .foregroundStyle(.secondary)
                                .padding(2)
                                .contentShape(Rectangle())
                        }
                        .buttonStyle(.plain)
                        .fixedSize()
                        .help("修改备注号码")
                        .accessibilityLabel("修改本机号码备注")
                    }

                    Spacer(minLength: 0)
                }
                .frame(maxWidth: .infinity, alignment: .leading)
            } else {
                HStack(alignment: .firstTextBaseline, spacing: 6) {
                    Text("未写入")
                        .foregroundStyle(.secondary)
                    if !iccid.isEmpty {
                        Button("补录") {
                            editingPhoneTarget = PhoneNumberEditTarget(iccid: iccid, imsi: imsi)
                        }
                        .buttonStyle(.plain)
                        .font(.caption)
                        .foregroundStyle(Color.accentColor)
                        .help("卡内未烧录本机号码，点击按 ICCID 添加备注号码")
                        .accessibilityLabel("补录本机号码")
                    }
                    Spacer(minLength: 0)
                }
                .frame(maxWidth: .infinity, alignment: .leading)
            }
        }
        .font(.callout)
    }

    private func msisdnSourceBadge(_ source: String?) -> (title: String, foreground: Color, background: Color, help: String)? {
        switch source {
        case "sim":
            return ("卡内", .secondary, Color.secondary.opacity(0.14), "读取自当前 SIM 卡内置记录")
        case "local_note":
            return ("备注", Color.accentColor, Color.accentColor.opacity(0.14), "来自本机保存的 ICCID 号码备注")
        case "module_note":
            return ("模块备注", Color.accentColor, Color.accentColor.opacity(0.14), "来自模块资料库保存的 ICCID 号码备注")
        default:
            return nil
        }
    }

    // MARK: - 实时流量

    private var trafficCard: some View {
        VStack(alignment: .leading, spacing: 10) {
            HStack(spacing: 10) {
                sectionTitle("网络与流量")
                Spacer()
                if store.busy && !store.networkRecovering {
                    ProgressView().controlSize(.small)
                }
                Button {
                    store.runCheck4G()
                } label: {
                    Text("检查 4G 出口")
                }
                .controlSize(.small)
                .disabled(store.busy || store.networkRecovering)
                Button(store.usbnetEnabled ? "关闭网卡" : "开启网卡") {
                    store.usbnetEnabled.toggle()
                    store.switchMode()
                }
                .controlSize(.small)
                .disabled(store.busy || store.networkRecovering || !store.usbnetLoaded)
            }
            if let traffic {
                if !traffic.available {
                    networkRecoveryRow(traffic)
                }
                HStack(spacing: 16) {
                    trafficItem("本次下载", trafficMetric(traffic.sessionRX))
                    Divider().frame(height: 26)
                    trafficItem("本次上传", trafficMetric(traffic.sessionTX))
                    Divider().frame(height: 26)
                    trafficItem("本次总流量", trafficMetric(traffic.sessionTotal))
                    Divider().frame(height: 26)
                    trafficItem("网卡累计", trafficMetric(trafficTotal))
                }
            } else {
                HStack(spacing: 8) {
                    ProgressView().controlSize(.small)
                    Text("读取流量数据…").foregroundStyle(.secondary)
                }
                .padding(.vertical, 12)
            }
            Divider()
            moduleIPv6Section
        }
        .padding(14)
        .frame(maxWidth: .infinity, alignment: .topLeading)
        .background(RoundedRectangle(cornerRadius: 10).fill(Color(nsColor: .controlBackgroundColor)))
        .overlay(RoundedRectangle(cornerRadius: 10).stroke(Color(nsColor: .separatorColor), lineWidth: 1))
    }

    private var moduleIPv6Section: some View {
        VStack(alignment: .leading, spacing: 6) {
            if !store.moduleIPv6Loaded {
                HStack(spacing: 8) {
                    Text("模块 IPv6").font(.callout)
                    Spacer()
                    ProgressView().controlSize(.small)
                    Text("读取中…").font(.caption).foregroundStyle(.secondary)
                }
            } else if let ipv6Status = store.moduleIPv6, ipv6Status.available {
                HStack(spacing: 8) {
                    Image(systemName: ipv6Status.enabled ? "network" : "network.slash")
                        .font(.callout)
                        .foregroundStyle(ipv6Status.enabled ? Color.orange : Color.secondary)
                        .accessibilityHidden(true)
                    Text("模块 IPv6").font(.callout)
                    Text(moduleIPv6Summary(ipv6Status))
                        .font(.caption)
                        .foregroundStyle(.secondary)
                        .lineLimit(1)
                        .truncationMode(.tail)
                    Spacer(minLength: 4)
                    moduleIPv6RefreshControl
                    Toggle("", isOn: Binding(
                        get: { ipv6Status.enabled },
                        set: { store.setModuleIPv6(enabled: $0) }
                    ))
                    .labelsHidden()
                    .toggleStyle(.switch)
                    .controlSize(.small)
                    .accessibilityLabel("模块 IPv6")
                    .disabled(store.moduleIPv6Busy || store.networkRecovering)
                }
                Text(moduleIPv6Hint(ipv6Status))
                    .font(.caption)
                    .foregroundStyle(.secondary)
                    .fixedSize(horizontal: false, vertical: true)
                if let error = store.moduleIPv6Error, !error.isEmpty {
                    moduleIPv6ErrorRow(error)
                }
            } else {
                HStack(spacing: 8) {
                    Text("模块 IPv6").font(.callout)
                    Spacer()
                    moduleIPv6RefreshControl
                }
                if store.moduleIPv6 == nil {
                    moduleIPv6ErrorRow(store.moduleIPv6Error ?? "读取模块 IPv6 状态失败。")
                } else {
                    Text(store.moduleIPv6?.error ?? "未识别到模块网卡（模块未连接或已关闭 USB 网卡）。")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                        .fixedSize(horizontal: false, vertical: true)
                }
            }
        }
    }

    @ViewBuilder
    private var moduleIPv6RefreshControl: some View {
        if store.moduleIPv6Busy || store.moduleIPv6Loading {
            ProgressView().controlSize(.small)
        } else {
            Button {
                store.loadModuleIPv6()
            } label: {
                Image(systemName: "arrow.clockwise")
                    .font(.caption)
            }
            .buttonStyle(.borderless)
            .help("刷新模块 IPv6 状态")
            .accessibilityLabel("刷新模块 IPv6 状态")
        }
    }

    private func moduleIPv6Summary(_ ipv6Status: ModuleIPv6Status) -> String {
        let state = ipv6Status.state?.trimmingCharacters(in: .whitespacesAndNewlines) ?? ""
        if ipv6Status.enabled {
            if !state.isEmpty {
                return "已开启（\(state) · 全局地址 \(ipv6Status.addressCount) 个）"
            }
            return "已开启（全局地址 \(ipv6Status.addressCount) 个）"
        }
        if !state.isEmpty, state.lowercased() != "off", state != "关闭" {
            return "已关闭（\(state)）"
        }
        return "已关闭"
    }

    private func moduleIPv6Hint(_ ipv6Status: ModuleIPv6Status) -> String {
        if ipv6Status.enabled {
            if ipv6Status.addressCount > 0 {
                return "模块网卡已获公网 IPv6，若 Wi-Fi 无 IPv6 则部分应用可能走 4G；关闭后回落 IPv4（切换需管理员授权）。"
            }
            return "模块网卡已启用 IPv6，暂未检测到全局地址；若后续获取且 Wi-Fi 无 IPv6，部分应用可能走 4G（切换需管理员授权）。"
        }
        if ipv6Status.addressCount > 0 {
            return "模块 IPv6 配置已关闭，但仍残留 \(ipv6Status.addressCount) 个全局地址，可稍后刷新确认（切换需管理员授权）。"
        }
        return "模块网卡不再持有公网 IPv6，流量将按系统默认网络走 IPv4（切换需管理员授权）。"
    }

    private func moduleIPv6ErrorRow(_ message: String) -> some View {
        HStack(alignment: .firstTextBaseline, spacing: 6) {
            Image(systemName: "exclamationmark.triangle.fill")
                .font(.caption)
                .foregroundStyle(.orange)
                .accessibilityHidden(true)
            Text(message)
                .font(.caption)
                .foregroundStyle(.primary)
                .fixedSize(horizontal: false, vertical: true)
        }
    }

    private func networkRecoveryRow(_ traffic: TrafficSnapshot) -> some View {
        HStack(spacing: 10) {
            if store.networkRecovering {
                ProgressView()
                    .controlSize(.small)
            } else {
                Image(systemName: "exclamationmark.triangle.fill")
                    .foregroundStyle(.orange)
                    .accessibilityHidden(true)
            }

            VStack(alignment: .leading, spacing: 2) {
                Text(store.networkRecoveryMessage ?? traffic.error ?? "实时流量不可用")
                    .font(.callout)
                Text(store.networkRecovering
                     ? "模块重启并重新连接通常需要 20–40 秒。"
                     : store.canRetryNetworkConnection
                         ? "可以尝试重新连接；恢复期间模块会短暂重启。"
                         : "请检查模块连接和 USB 网卡状态。")
                    .font(.caption)
                    .foregroundStyle(Color.primary.opacity(0.7))
            }

            Spacer(minLength: 8)

            if store.canRetryNetworkConnection || store.networkRecovering {
                Button(store.networkRecovering ? "正在连接…" : "重试连接") {
                    store.retryNetworkConnection()
                }
                .controlSize(.small)
                .disabled(store.networkRecovering || store.busy || !store.callStatus.isIdle)
                .help(store.callStatus.isIdle
                      ? "重启 4G 模块并等待网卡恢复"
                      : "需要在通话空闲时重试")
                .accessibilityHint("重启 4G 模块并等待网卡恢复")
            }
        }
        .padding(10)
        .background(
            RoundedRectangle(cornerRadius: 8)
                .fill(Color.orange.opacity(colorScheme == .dark ? 0.12 : 0.08)))
    }

    // MARK: - 网卡优先级

    private var priorityCard: some View {
        VStack(alignment: .leading, spacing: 10) {
            HStack(spacing: 10) {
                sectionTitle("网卡优先级")
                Spacer()
                Button("应用顺序") {
                    store.saveOrder()
                }
                .controlSize(.small)
                .disabled(store.services.count < 2)
                Button {
                    store.loadServices()
                } label: {
                    Image(systemName: "arrow.clockwise")
                }
                .controlSize(.small)
                .help("刷新服务列表")
            }
            if store.servicesLoaded {
                if store.services.isEmpty {
                    Text("未读取到网络服务").font(.caption).foregroundStyle(.secondary)
                } else {
                    VStack(spacing: 4) {
                        ForEach(Array(store.services.enumerated()), id: \.element.id) { index, service in
                            ServiceRowView(
                                index: index,
                                service: service,
                                isDragging: draggedService == index)
                            .onDrag {
                                draggedService = index
                                return NSItemProvider(object: service.name as NSString)
                            } preview: {
                                Text(service.name)
                                    .font(.callout)
                                    .padding(.horizontal, 12).padding(.vertical, 6)
                                    .background(RoundedRectangle(cornerRadius: 6).fill(Color(nsColor: .controlBackgroundColor)))
                                    .overlay(RoundedRectangle(cornerRadius: 6).stroke(Color.accentColor, lineWidth: 1))
                            }
                            .onDrop(
                                of: [.text],
                                delegate: ServiceDropDelegate(
                                    destination: index,
                                    dragged: $draggedService,
                                    onMove: { from, to in store.moveService(from, to: to) }))
                        }
                    }
                    HStack(spacing: 10) {
                        if let orderMessage = store.orderMessage {
                            Text(orderMessage).font(.caption).foregroundStyle(.green)
                        }
                        if let orderError = store.orderError {
                            Text(orderError).font(.caption).foregroundStyle(.red)
                                .lineLimit(2)
                        }
                        Spacer()
                    }
                }
            } else {
                HStack(spacing: 8) {
                    ProgressView().controlSize(.small)
                    Text("读取网络服务…").foregroundStyle(.secondary)
                }
            }
        }
        .padding(14)
        .frame(maxWidth: .infinity, alignment: .topLeading)
        .background(RoundedRectangle(cornerRadius: 10).fill(Color(nsColor: .controlBackgroundColor)))
        .overlay(RoundedRectangle(cornerRadius: 10).stroke(Color(nsColor: .separatorColor), lineWidth: 1))
    }

    // MARK: - 短信保存

    private var smsCard: some View {
        VStack(alignment: .leading, spacing: 8) {
            Text("短信保存").font(.callout.bold())
            switchRow("接管模块短信", isOn: Binding(
                get: { store.smsAdopt },
                set: { store.setSMSAdopt($0) }
            ))
            switchRow("新短信通知", isOn: $smsStore.notificationsEnabled) {
                requestNotificationAuth()
            }
            if let storage = smsStore.storage {
                HStack(spacing: 8) {
                    Text("存储").font(.caption).foregroundStyle(.secondary)
                    storageBadge("SIM 卡", storage.usage?["SM"])
                    storageBadge("模块", storage.usage?["ME"])
                }
            }
            Text(store.smsAdopt
                 ? "已接管：收到的短信将保存到本机，并自动清理 SIM 卡与模块中的原始短信。"
                 : "未接管：短信保留在 SIM 卡与模块存储中，由模块存储管理。")
                .font(.caption)
                .foregroundStyle(.secondary)
        }
        .padding(14)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(RoundedRectangle(cornerRadius: 10).fill(Color(nsColor: .controlBackgroundColor)))
        .overlay(RoundedRectangle(cornerRadius: 10).stroke(Color(nsColor: .separatorColor), lineWidth: 1))
        .alert("通知权限被拒绝", isPresented: $showNotifyDeniedAlert) {
            Button("好", role: .cancel) {}
        } message: {
            Text("请在 系统设置 → 通知 中允许 DJOneHub 的通知后再开启。")
        }
    }

    /// 标题在左、开关在右的一行
    private func switchRow(_ title: String, isOn: Binding<Bool>, onChange: (() -> Void)? = nil) -> some View {
        HStack(spacing: 8) {
            Text(title).font(.callout)
            Spacer()
            Toggle("", isOn: isOn)
                .toggleStyle(.switch)
                .controlSize(.small)
                .labelsHidden()
                .accessibilityLabel(title)
                .onChange(of: isOn.wrappedValue) { on in
                    if on { onChange?() }
                }
        }
    }

    private func storageBadge(_ title: String, _ usage: SMSStorageUsage?) -> some View {
        guard let usage else {
            return AnyView(EmptyView())
        }
        let full = usage.used >= usage.total && usage.total > 0
        return AnyView(
            Text("\(title) \(usage.used)/\(usage.total)")
                .font(.caption)
                .foregroundStyle(full ? Color.red : Color.secondary)
                .padding(.horizontal, 6).padding(.vertical, 2)
                .background(Capsule().fill(full ? Color.red.opacity(0.12) : Color.gray.opacity(0.12)))
        )
    }

    private func requestNotificationAuth() {
        Task {
            if await !smsStore.ensureAuthorization() {
                smsStore.notificationsEnabled = false
                showNotifyDeniedAlert = true
            }
        }
    }

    private func setAutoLaunch(_ enabled: Bool) {
        do {
            try AutoLaunch.setEnabled(enabled)
            autoLaunchEnabled = enabled
            store.toast = ToastItem(message: enabled ? "已开启开机自启，下次登录自动在后台运行" : "已关闭开机自启", isSuccess: true)
        } catch {
            autoLaunchEnabled = AutoLaunch.isEnabled
            store.toast = ToastItem(message: "设置失败：\(error.localizedDescription)", isSuccess: false, title: "开机自启")
        }
    }

    private func setSilentLaunch(_ enabled: Bool) {
        UserDefaults.standard.set(enabled, forKey: "silentLaunch")
        silentLaunchEnabled = enabled
        store.toast = ToastItem(message: enabled ? "已开启静默启动，下次启动不显示主窗口" : "已关闭静默启动", isSuccess: true)
    }

    // MARK: - 启动选项

    private var launchOptionsCard: some View {
        VStack(alignment: .leading, spacing: 8) {
            Text("应用设置").font(.callout.bold())

            switchRow("开机自启", isOn: Binding(
                get: { autoLaunchEnabled },
                set: { setAutoLaunch($0) }
            ))
            .help("登录系统后自动在后台运行")

            switchRow("静默启动", isOn: Binding(
                get: { silentLaunchEnabled },
                set: { setSilentLaunch($0) }
            ))
            .help("启动应用时不显示主窗口，仅后台运行（可通过菜单栏图标打开）")

            Divider().padding(.vertical, 2)

            Text("菜单栏显示").font(.callout.bold())

            switchRow("信号强度", isOn: $menuBarShowSignal)
                .help("使用四级信号图标显示当前蜂窝信号强度")

            switchRow("下载速率", isOn: $menuBarShowDownload)
                .help("在菜单栏显示实时下载速率")

            switchRow("上传速率", isOn: $menuBarShowUpload)
                .help("在菜单栏显示实时上传速率")

            Text("全部关闭时，仅显示原来的应用图标（默认）。")
                .font(.caption)
                .foregroundStyle(.secondary)
        }
        .padding(14)
        .frame(maxWidth: .infinity, alignment: .leading)
        .background(RoundedRectangle(cornerRadius: 10).fill(Color(nsColor: .controlBackgroundColor)))
        .overlay(RoundedRectangle(cornerRadius: 10).stroke(Color(nsColor: .separatorColor), lineWidth: 1))
        .onChange(of: menuBarShowSignal) { _ in
            notifyMenuBarDisplayOptionsChanged()
        }
        .onChange(of: menuBarShowDownload) { _ in
            notifyMenuBarDisplayOptionsChanged()
        }
        .onChange(of: menuBarShowUpload) { _ in
            notifyMenuBarDisplayOptionsChanged()
        }
    }

    private func notifyMenuBarDisplayOptionsChanged() {
        NotificationCenter.default.post(
            name: MenuBarDisplayOptions.didChangeNotification, object: nil)
    }

    // MARK: - 组件

    private func sectionTitle(_ title: String) -> some View {
        Text(title).font(.callout.bold())
    }

    private func row(_ key: String, _ value: String) -> some View {
        HStack(alignment: .firstTextBaseline, spacing: 8) {
            Text(key)
                .foregroundStyle(.secondary)
                .frame(width: 60, alignment: .leading)
            Button {
                copyValue(value)
            } label: {
                Text(copiedValue == value ? "已复制 ✓" : value)
                    .foregroundStyle(copiedValue == value ? Color.green : Color.primary)
                    .lineLimit(1)
                    .truncationMode(.middle)
                    .frame(maxWidth: .infinity, alignment: .leading)
                    .contentShape(Rectangle())
            }
            .buttonStyle(.plain)
            .help("点击复制")
        }
        .font(.callout)
    }

    private func copyValue(_ value: String, feedbackKey: String? = nil) {
        let token = feedbackKey ?? value
        NSPasteboard.general.clearContents()
        NSPasteboard.general.setString(value, forType: .string)
        copiedValue = token
        Task {
            try? await Task.sleep(nanoseconds: 1_500_000_000)
            if copiedValue == token {
                copiedValue = nil
            }
        }
    }

    private func trafficItem(_ title: String, _ value: String) -> some View {
        VStack(spacing: 3) {
            Text(title).font(.caption).foregroundStyle(.secondary)
            Text(value).font(.headline.monospacedDigit())
                .lineLimit(1)
                .minimumScaleFactor(0.7)
        }
        .frame(maxWidth: .infinity)
    }

    private func signalBars(dbm: Int) -> some View {
        let level: Int
        switch dbm {
        case ..<(-100): level = 0
        case ..<(-90): level = 1
        case ..<(-80): level = 2
        case ..<(-65): level = 3
        default: level = 4
        }
        return HStack(alignment: .bottom, spacing: 2) {
            ForEach(0..<4, id: \.self) { i in
                RoundedRectangle(cornerRadius: 1)
                    .fill(i < level ? Color.green : Color.gray.opacity(0.35))
                    .frame(width: 3, height: CGFloat(5 + i * 3))
            }
        }
    }

    private func formatBytes(_ bytes: UInt64?) -> String {
        guard let bytes else { return "-" }
        let formatter = ByteCountFormatter()
        formatter.countStyle = .binary
        formatter.allowedUnits = [.useKB, .useMB, .useGB]
        return formatter.string(fromByteCount: Int64(bytes))
    }

    /// 网卡不可用时显示 "-"，避免后端返回的 0 值造成误导
    private func trafficMetric(_ bytes: UInt64?) -> String {
        guard traffic?.available == true else { return "-" }
        return formatBytes(bytes)
    }

    private var trafficTotal: UInt64? {
        guard let rx = traffic?.rxBytes, let tx = traffic?.txBytes else { return nil }
        return rx + tx
    }
}

/// 提示气泡
struct ToastBubble: View {
    let toast: ToastItem
    let onClose: () -> Void

    var body: some View {
        HStack(alignment: .top, spacing: 8) {
            Image(systemName: toast.icon ?? (toast.isSuccess ? "checkmark.circle.fill" : "xmark.circle.fill"))
                .foregroundStyle(toast.isSuccess ? .green : .red)
            VStack(alignment: .leading, spacing: 2) {
                Text(toast.title ?? (toast.isSuccess ? "检查完成" : "检查失败"))
                    .font(.callout.bold())
                Text(toast.message)
                    .font(.caption)
                    .foregroundStyle(.secondary)
                    .textSelection(.enabled)
            }
            Spacer(minLength: 8)
            Button {
                onClose()
            } label: {
                Image(systemName: "xmark")
                    .font(.caption)
                    .foregroundStyle(.secondary)
            }
            .buttonStyle(.plain)
            .help("关闭")
        }
        .padding(12)
        .frame(maxWidth: 360, alignment: .leading)
        .background(RoundedRectangle(cornerRadius: 10).fill(Color(nsColor: .windowBackgroundColor)))
        .overlay(RoundedRectangle(cornerRadius: 10).stroke(Color(nsColor: .separatorColor), lineWidth: 1))
        .shadow(color: .black.opacity(0.15), radius: 8, y: 2)
    }
}

/// 网卡优先级单行视图
struct ServiceRowView: View {
    let index: Int
    let service: NetworkService
    let isDragging: Bool

    var body: some View {
        HStack(spacing: 8) {
            Image(systemName: "line.3.horizontal")
                .font(.caption)
                .foregroundStyle(.tertiary)
            Text("\(index + 1)")
                .font(.callout.monospacedDigit())
                .foregroundStyle(.secondary)
                .frame(width: 18, alignment: .leading)
            Text(service.name)
                .font(.callout)
                .lineLimit(1)
                .truncationMode(.middle)
            badge
            Spacer()
        }
        .padding(.horizontal, 8)
        .padding(.vertical, 4)
        .background(
            RoundedRectangle(cornerRadius: 6)
                .fill(isDragging ? Color.accentColor.opacity(0.12) : Color.clear))
        .contentShape(Rectangle())
    }

    @ViewBuilder
    private var badge: some View {
        if service.module == true {
            Text("模块网卡")
                .font(.caption2.bold())
                .padding(.horizontal, 5).padding(.vertical, 1)
                .background(Capsule().fill(Color.green.opacity(0.18)))
                .foregroundStyle(.green)
        } else if service.usb == true {
            Text("USB")
                .font(.caption2.bold())
                .padding(.horizontal, 5).padding(.vertical, 1)
                .background(Capsule().fill(Color.accentColor.opacity(0.15)))
                .foregroundStyle(Color.accentColor)
        }
    }
}

/// 网卡优先级行的拖拽排序代理
struct ServiceDropDelegate: DropDelegate {
    let destination: Int
    @Binding var dragged: Int?
    let onMove: (Int, Int) -> Void

    func dropEntered(info: DropInfo) {
        guard let from = dragged, from != destination else { return }
        withAnimation(.easeOut(duration: 0.12)) {
            onMove(from, destination)
        }
        dragged = destination
    }

    func dropUpdated(info: DropInfo) -> DropProposal? {
        DropProposal(operation: .move)
    }

    func performDrop(info: DropInfo) -> Bool {
        dragged = nil
        return true
    }
}

/// 瀑布流布局：按可用宽度自适应分列，每个子视图放入当前最矮的一列，保持各自自然高度
struct WaterfallLayout: Layout {
    var minColumnWidth: CGFloat
    var spacing: CGFloat = 12

    func sizeThatFits(proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) -> CGSize {
        let width = proposal.width ?? 780
        let columns = columnCount(for: width)
        let columnWidth = (width - CGFloat(columns - 1) * spacing) / CGFloat(columns)
        var heights = [CGFloat](repeating: 0, count: columns)
        for subview in subviews {
            let size = subview.sizeThatFits(ProposedViewSize(width: columnWidth, height: nil))
            let index = heights.indices.min { heights[$0] < heights[$1] }!
            heights[index] += size.height + spacing
        }
        let height = (heights.max() ?? 0) - (subviews.isEmpty ? 0 : spacing)
        return CGSize(width: width, height: max(0, height))
    }

    func placeSubviews(in bounds: CGRect, proposal: ProposedViewSize, subviews: Subviews, cache: inout ()) {
        let columns = columnCount(for: bounds.width)
        let columnWidth = (bounds.width - CGFloat(columns - 1) * spacing) / CGFloat(columns)
        var xOffsets = (0..<columns).map { CGFloat($0) * (columnWidth + spacing) }
        var heights = [CGFloat](repeating: 0, count: columns)
        for subview in subviews {
            let size = subview.sizeThatFits(ProposedViewSize(width: columnWidth, height: nil))
            let index = heights.indices.min { heights[$0] < heights[$1] }!
            subview.place(
                at: CGPoint(x: bounds.minX + xOffsets[index], y: bounds.minY + heights[index]),
                proposal: ProposedViewSize(size))
            heights[index] += size.height + spacing
        }
    }

    private func columnCount(for width: CGFloat) -> Int {
        max(1, Int((width + spacing) / (minColumnWidth + spacing)))
    }
}

private struct PhoneNumberEditTarget: Identifiable {
    let iccid: String
    let imsi: String?
    var id: String { iccid }
}

/// 首页极简本机号码备注编辑弹窗：聚焦号码输入与模块资料库同步，自动保留该 ICCID 既有的名称与标签。
private struct PhoneNumberNoteSheet: View {
    @Environment(\.dismiss) private var dismiss
    let iccid: String
    let imsi: String?
    let onSaved: () -> Void

    @State private var phone = ""
    @State private var existingLabel = ""
    @State private var existingTags = ""
    @State private var matchedICCIDKey: String?
    @State private var saveToModule = false
    @State private var moduleStatus: String?
    @State private var moduleUnavailableReason: String?
    @State private var isLoading = true
    @State private var isSaving = false
    @State private var statusMessage: String?
    @State private var statusIsError = false

    private var trimmedPhone: String {
        phone.trimmingCharacters(in: .whitespacesAndNewlines)
    }

    private var formattedPreview: FormattedPhoneNumber {
        PhoneNumberFormatter.shared.format(trimmedPhone, imsi: imsi, iccid: iccid)
    }

    private var normalizedPhoneForSave: String {
        trimmedPhone.isEmpty ? "" : formattedPreview.compactE164
    }

    private var validationError: String? {
        if normalizedPhoneForSave.count > 80 {
            return "本地备注号码最多 80 个字符。"
        }
        if saveToModule && normalizedPhoneForSave.count > 40 {
            return "模块资料库号码最多 40 个字符。"
        }
        return nil
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            Text("本机号码备注")
                .font(.headline)

            Text("SIM 卡未内置号码时，按 ICCID（…\(String(iccid.suffix(6)))）保存备注号码，不会改写 SIM 卡本身。")
                .font(.caption)
                .foregroundStyle(.secondary)
                .fixedSize(horizontal: false, vertical: true)

            if isLoading {
                HStack(spacing: 8) {
                    ProgressView().controlSize(.small)
                    Text("正在读取已有资料…")
                        .font(.callout)
                        .foregroundStyle(.secondary)
                }
                .padding(.vertical, 6)
            } else {
                VStack(alignment: .leading, spacing: 10) {
                    TextField("支持各国号码，如 +86 138… / +1 (213)…", text: $phone)
                        .textFieldStyle(.roundedBorder)
                        .disabled(isSaving)
                        .onSubmit {
                            if !isSaving && validationError == nil {
                                save()
                            }
                        }

                    if !trimmedPhone.isEmpty {
                        if formattedPreview.isRecognized {
                            Text(normalizedPhoneForSave == trimmedPhone
                                 ? "识别格式：\(formattedPreview.displayInternational)"
                                 : "识别格式：\(formattedPreview.displayInternational)（将保存为 \(normalizedPhoneForSave)）")
                                .font(.caption)
                                .foregroundStyle(.secondary)
                        } else {
                            Text("未匹配标准国际号码规则，将按输入原样保存。")
                                .font(.caption)
                                .foregroundStyle(.secondary)
                        }
                    }

                    Toggle("同时保存到模块资料库", isOn: $saveToModule)
                        .disabled(moduleStatus == nil || isSaving)

                    if let moduleStatus {
                        Text("模块资料库容量：\(moduleStatus)（号码最多 40 个字符）。")
                            .font(.caption)
                            .foregroundStyle(.secondary)
                    } else {
                        Text(moduleUnavailableReason.map { "模块资料库当前不可用：\($0)" } ?? "模块资料库当前不可用，本次仅保存到本机。")
                            .font(.caption)
                            .foregroundStyle(.secondary)
                            .fixedSize(horizontal: false, vertical: true)
                    }

                    if !existingLabel.isEmpty || !existingTags.isEmpty {
                        Text("保存时将保留该卡片已有的名称与标签资料。")
                            .font(.caption)
                            .foregroundStyle(.secondary)
                    }
                }
            }

            if let validationError {
                Label(validationError, systemImage: "exclamationmark.triangle.fill")
                    .font(.caption)
                    .foregroundStyle(.red)
            }

            if let statusMessage {
                Text(statusMessage)
                    .font(.callout)
                    .foregroundStyle(statusIsError ? .red : .orange)
                    .fixedSize(horizontal: false, vertical: true)
            }

            HStack {
                Button("清空") {
                    phone = ""
                }
                .disabled(isLoading || isSaving || phone.isEmpty)

                Spacer()

                Button("取消") { dismiss() }
                    .keyboardShortcut(.cancelAction)
                    .disabled(isSaving)

                Button {
                    save()
                } label: {
                    if isSaving {
                        ProgressView().controlSize(.small)
                    } else {
                        Text("保存")
                    }
                }
                .buttonStyle(.borderedProminent)
                .keyboardShortcut(.defaultAction)
                .disabled(isLoading || isSaving || validationError != nil)
            }
        }
        .padding(20)
        .frame(width: 420)
        .interactiveDismissDisabled(isSaving)
        .onAppear {
            loadExistingNote()
        }
    }

    private func loadExistingNote() {
        isLoading = true
        statusMessage = nil
        Task {
            async let localResult = fetchNotes()
            async let moduleResult = fetchModuleNotes()
            let (localResp, moduleResp) = await (localResult, moduleResult)

            await MainActor.run {
                let localMatch = matchNote(in: localResp.value?.notes, iccid: iccid)
                let moduleMatch = matchModuleNote(in: moduleResp.value?.notes, iccid: iccid)

                matchedICCIDKey = localMatch?.key ?? moduleMatch?.key ?? iccid
                phone = localMatch?.note.phone ?? moduleMatch?.note.phone ?? ""
                existingLabel = localMatch?.note.label ?? moduleMatch?.note.label ?? ""
                existingTags = localMatch?.note.tags ?? moduleMatch?.note.tags ?? ""

                if let mod = moduleResp.value {
                    moduleStatus = "\(mod.used ?? 0)/\(mod.total ?? 0)"
                    moduleUnavailableReason = nil
                    saveToModule = true
                } else {
                    moduleStatus = nil
                    moduleUnavailableReason = moduleResp.error
                    saveToModule = false
                }
                isLoading = false
            }
        }
    }

    private func fetchNotes() async -> (value: NotesResponse?, error: String?) {
        do {
            let value: NotesResponse = try await APIClient().get("api/esim/notes")
            return (value, nil)
        } catch {
            return (nil, error.localizedDescription)
        }
    }

    private func fetchModuleNotes() async -> (value: ModuleNotesResponse?, error: String?) {
        do {
            let value: ModuleNotesResponse = try await APIClient().get("api/esim/module-notes")
            return (value, nil)
        } catch {
            return (nil, error.localizedDescription)
        }
    }

    private func normalizeICCID(_ value: String) -> String {
        var trimmed = value.trimmingCharacters(in: .whitespacesAndNewlines)
        while trimmed.last == "F" || trimmed.last == "f" {
            trimmed.removeLast()
        }
        return trimmed
    }

    private func matchNote(in map: [String: ProfileNote]?, iccid: String) -> (key: String, note: ProfileNote)? {
        guard let map else { return nil }
        if let exact = map[iccid] {
            return (iccid, exact)
        }
        let target = normalizeICCID(iccid)
        guard !target.isEmpty else { return nil }
        for (key, note) in map where normalizeICCID(key) == target {
            return (key, note)
        }
        return nil
    }

    private func matchModuleNote(in map: [String: ModuleProfileNote]?, iccid: String) -> (key: String, note: ModuleProfileNote)? {
        guard let map else { return nil }
        if let exact = map[iccid] {
            return (iccid, exact)
        }
        let target = normalizeICCID(iccid)
        guard !target.isEmpty else { return nil }
        for (key, note) in map where normalizeICCID(key) == target {
            return (key, note)
        }
        return nil
    }

    private func save() {
        isSaving = true
        statusMessage = nil
        let targetICCID = matchedICCIDKey ?? iccid
        let newPhone = normalizedPhoneForSave
        let labelToKeep = existingLabel
        let tagsToKeep = existingTags
        let shouldSaveToModule = saveToModule

        Task {
            let client = APIClient()
            var localError: String?
            var moduleError: String?
            var localSaved = false
            var moduleSaved = false

            do {
                let _: MessageResponse = try await client.send(
                    "api/esim/notes", method: "PUT",
                    body: SaveNoteRequest(
                        iccid: targetICCID,
                        label: labelToKeep,
                        phone: newPhone,
                        tags: tagsToKeep))
                localSaved = true
            } catch {
                localError = error.localizedDescription
            }

            if shouldSaveToModule {
                do {
                    let _: MessageResponse = try await client.send(
                        "api/esim/module-notes", method: "PUT",
                        body: SaveModuleNoteRequest(
                            iccid: targetICCID,
                            label: labelToKeep,
                            phone: newPhone,
                            tags: tagsToKeep))
                    moduleSaved = true
                } catch {
                    moduleError = error.localizedDescription
                }
            }

            await MainActor.run {
                isSaving = false
                if localSaved && (!shouldSaveToModule || moduleSaved) {
                    onSaved()
                    dismiss()
                    return
                }
                if localSaved {
                    statusMessage = "本地备注已保存；模块写入失败：\(moduleError ?? "未知错误")"
                    statusIsError = false
                    onSaved()
                } else if moduleSaved {
                    statusMessage = "模块资料已保存；本地保存失败：\(localError ?? "未知错误")"
                    statusIsError = false
                    onSaved()
                } else {
                    let failures = [localError.map { "本地：\($0)" }, moduleError.map { "模块：\($0)" }]
                        .compactMap { $0 }
                        .joined(separator: "；")
                    statusMessage = failures.isEmpty ? "保存失败" : failures
                    statusIsError = true
                }
            }
        }
    }
}
