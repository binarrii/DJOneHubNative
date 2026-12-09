import Foundation
import Combine
import AppKit
import UserNotifications

/// 短信数据缓存：后台持续轮询后端，检测到新收到的短信时弹出 macOS 系统通知。
@MainActor
final class SMSStore: ObservableObject {
    static let shared = SMSStore(
        backend: BackendProcess.shared,
        attentionStore: .shared)

    @Published var items: [SMSItem] = []
    @Published var status: SMSStatus?
    @Published var storage: SMSStorageResponse?
    @Published var lastError: String?
    @Published var busy = false
    /// 当前是否正在查看短信页（正在查看时不再重复弹通知）
    @Published var viewingSMS = false
    /// 点击通知后要打开的会话号码（由短信页消费后清空）
    @Published var pendingOpenSender: String?
    /// 尚未在对应会话中查看的接收短信 ID（持久化到 UserDefaults）
    @Published private(set) var unreadIDs = Set<String>()
    /// 当前打开会话中用于展示“未读分隔线”的短信 ID 集合（仅内存态，切走会话或关窗后清空）
    @Published private(set) var displayedUnreadIDs = Set<String>()
    /// 当前“未读分隔线”所属的会话键
    @Published private(set) var displayedUnreadPhone: String?
    /// 当前短信页选中的会话键
    private(set) var activeConversationPhone: String?

    /// 新短信通知开关（默认开启，持久化到 UserDefaults）
    @Published var notificationsEnabled: Bool {
        didSet {
            defaults.set(notificationsEnabled, forKey: Self.enabledKey)
        }
    }

    /// 测试或外部可注入主窗口可见活跃判定；生产环境默认检测 App 与主窗口状态
    var isMainWindowActiveProvider: (() -> Bool)?

    private static let enabledKey = "smsNotificationsEnabled"
    private static let seenKey = "smsSeenIDs"
    private static let seenSeededKey = "smsSeenIDsSeeded"
    private static let unreadKey = "smsUnreadIDs"
    private static let maxTrackedIDs = 2_000

    private let backend: BackendProcess
    private let attentionStore: AttentionStore
    private let defaults: UserDefaults
    private var timer: Timer?
    private var refreshInFlight = false
    private var cancellables = Set<AnyCancellable>()
    /// 首次拉取仅记录已存在的短信，不弹通知，避免启动时把历史短信全部通知一遍
    private var didSeed = false
    private var seenIDs = Set<String>()
    private var seenOrder: [String] = []
    private var unreadOrder: [String] = []
    /// 当前展示的未读批次是否已被用户交互或切出过前台；若为 true，后续新短信将把分隔线推进到新批次起点
    private var displayedBatchInteracted = false
    /// 用户在当前会话内手动点击“标为未读”后，暂缓自动消掉未读状态，直到离开该会话后再进入
    private var manualUnreadHoldPhone: String?
    /// 防止并发重复弹出授权框
    private var authRequestInFlight = false

    init(
        backend: BackendProcess,
        attentionStore: AttentionStore,
        defaults: UserDefaults = .standard
    ) {
        self.backend = backend
        self.attentionStore = attentionStore
        self.defaults = defaults
        if defaults.object(forKey: Self.enabledKey) == nil {
            defaults.set(true, forKey: Self.enabledKey)
        }
        notificationsEnabled = defaults.bool(forKey: Self.enabledKey)
        seenOrder = defaults.stringArray(forKey: Self.seenKey) ?? []
        seenIDs = Set(seenOrder)
        unreadOrder = defaults.stringArray(forKey: Self.unreadKey) ?? []
        unreadIDs = Set(unreadOrder)
        didSeed = defaults.bool(forKey: Self.seenSeededKey)
            || !seenOrder.isEmpty

        backend.$state
            .receive(on: RunLoop.main)
            .sink { [weak self] state in
                guard let self else { return }
                switch state {
                case .running:
                    self.startPolling()
                default:
                    self.stopPolling()
                }
            }
            .store(in: &cancellables)
    }

    // MARK: - 轮询

    private func startPolling() {
        guard timer == nil else { return }
        timer = Timer.scheduledTimer(withTimeInterval: 3, repeats: true) { [weak self] _ in
            Task { @MainActor [weak self] in
                self?.refresh()
            }
        }
        refresh()
    }

    private func stopPolling() {
        timer?.invalidate()
        timer = nil
    }

    func refresh(force: Bool = false) {
        guard case .running = backend.state else { return }
        guard !refreshInFlight else { return }
        refreshInFlight = true
        if force { busy = true }
        let client = APIClient()
        Task {
            defer { refreshInFlight = false }
            do {
                let st: SMSStatus = try await client.get("api/sms/status")
                if force || items.isEmpty {
                    let _: SMSRefreshResult = try await client.send("api/sms/refresh")
                }
                let list: [SMSItem] = try await client.get("api/sms")
                let storageRes: SMSStorageResponse? = try? await client.get("api/sms/storage")
                status = st
                storage = storageRes
                lastError = nil
                busy = false
                await handleNewMessages(list)
                items = list
                acknowledgeActiveConversationIfNeeded()
            } catch {
                busy = false
                lastError = error.localizedDescription
            }
        }
    }

    // MARK: - 新短信检测与通知

    /// 确保已获得通知授权（未决定时弹出系统授权框），返回是否可用
    func ensureAuthorization() async -> Bool {
        let center = UNUserNotificationCenter.current()
        let settings = await center.notificationSettings()
        switch settings.authorizationStatus {
        case .authorized, .provisional, .ephemeral:
            return true
        case .notDetermined:
            guard !authRequestInFlight else { return false }
            authRequestInFlight = true
            defer { authRequestInFlight = false }
            do {
                return try await center.requestAuthorization(options: [.alert, .sound])
            } catch {
                return false
            }
        case .denied:
            return false
        @unknown default:
            return false
        }
    }

    /// 同步处理新拉取的接收短信，返回本次新发现的接收短信（按时间正序）
    @discardableResult
    func processIncomingMessages(_ list: [SMSItem]) -> [SMSItem] {
        let incoming = list.filter { !$0.isOutgoing }
        let currentIDs = Set(incoming.map(\.id))
        let newOnes = didSeed
            ? incoming.filter { !seenIDs.contains($0.id) }.sorted(by: { $0.timestamp < $1.timestamp })
            : []
        markSeen(currentIDs)
        if !didSeed {
            didSeed = true
            defaults.set(true, forKey: Self.seenSeededKey)
            return []
        }
        guard !newOnes.isEmpty else { return [] }

        var newlyUnreadIDs: [String] = []
        for item in newOnes {
            let phone = item.conversationKey
            if isActivelyReading(phone: phone), manualUnreadHoldPhone != phone {
                if displayedUnreadPhone != phone || displayedBatchInteracted || displayedUnreadIDs.isEmpty {
                    displayedUnreadPhone = phone
                    displayedUnreadIDs = [item.id]
                    displayedBatchInteracted = false
                } else {
                    displayedUnreadIDs.insert(item.id)
                }
            } else {
                newlyUnreadIDs.append(item.id)
                if displayedUnreadPhone == phone, displayedBatchInteracted {
                    displayedUnreadIDs.removeAll()
                    displayedBatchInteracted = false
                }
            }
        }
        if !newlyUnreadIDs.isEmpty {
            insertUnread(newlyUnreadIDs)
        }
        return newOnes
    }

    private func handleNewMessages(_ list: [SMSItem]) async {
        let newOnes = processIncomingMessages(list)
        guard !newOnes.isEmpty else { return }
        let isVisible = viewingSMS && isMainWindowVisibleAndActive
        attentionStore.recordIncomingSMS(count: newOnes.count, isVisible: isVisible)
        // 正在短信页查看时无需再弹通知（App 在前台）
        guard !isVisible, notificationsEnabled else { return }
        // 未授权时请求授权（首次收到短信时弹出系统授权框）
        guard await ensureAuthorization() else { return }
        for item in newOnes {
            postNotification(for: item)
        }
    }

    private func markSeen(_ ids: Set<String>) {
        for id in ids where !seenIDs.contains(id) {
            seenIDs.insert(id)
            seenOrder.append(id)
        }
        // 只保留最近 2000 条记录，避免无限增长
        if seenOrder.count > Self.maxTrackedIDs {
            let overflow = seenOrder.count - Self.maxTrackedIDs
            for id in seenOrder.prefix(overflow) {
                seenIDs.remove(id)
            }
            seenOrder.removeFirst(overflow)
        }
        defaults.set(Array(seenOrder), forKey: Self.seenKey)
    }

    // MARK: - 未读状态与会话分隔线

    private var isMainWindowVisibleAndActive: Bool {
        if let isMainWindowActiveProvider {
            return isMainWindowActiveProvider()
        }
        guard NSApp.isActive else { return false }
        if let keyWindow = NSApp.keyWindow {
            if keyWindow is NSPanel && keyWindow.sheetParent == nil {
                return false
            }
            return keyWindow.isVisible && !keyWindow.isMiniaturized
        }
        return NSApp.windows.contains { window in
            !(window is NSPanel) && window.parent == nil && window.isVisible && !window.isMiniaturized
        }
    }

    private func isActivelyReading(phone: String) -> Bool {
        viewingSMS && activeConversationPhone == phone && isMainWindowVisibleAndActive
    }

    func unreadCount(for phone: String) -> Int {
        guard !unreadIDs.isEmpty else { return 0 }
        return items.reduce(into: 0) { count, item in
            if !item.isOutgoing, item.conversationKey == phone, unreadIDs.contains(item.id) {
                count += 1
            }
        }
    }

    func effectiveUnreadIDs(for phone: String) -> Set<String> {
        let pending = Set(
            items.compactMap { item -> String? in
                guard !item.isOutgoing, item.conversationKey == phone, unreadIDs.contains(item.id) else {
                    return nil
                }
                return item.id
            }
        )
        if !pending.isEmpty {
            if displayedUnreadPhone == phone && !displayedBatchInteracted {
                return pending.union(displayedUnreadIDs)
            }
            return pending
        }
        guard displayedUnreadPhone == phone else { return [] }
        return displayedUnreadIDs
    }

    func setActiveConversation(_ phone: String?) {
        if activeConversationPhone != phone {
            if manualUnreadHoldPhone != nil, manualUnreadHoldPhone != phone {
                manualUnreadHoldPhone = nil
            }
            displayedUnreadPhone = nil
            displayedUnreadIDs.removeAll()
            displayedBatchInteracted = false
            activeConversationPhone = phone
        }
        acknowledgeActiveConversationIfNeeded()
    }

    func acknowledgeActiveConversationIfNeeded() {
        guard let phone = activeConversationPhone,
              isActivelyReading(phone: phone),
              manualUnreadHoldPhone != phone else { return }
        let pendingIDs = Set(
            items.compactMap { item -> String? in
                guard !item.isOutgoing, item.conversationKey == phone, unreadIDs.contains(item.id) else {
                    return nil
                }
                return item.id
            }
        )
        guard !pendingIDs.isEmpty else { return }
        if displayedUnreadPhone == phone && !displayedBatchInteracted {
            displayedUnreadIDs.formUnion(pendingIDs)
        } else {
            displayedUnreadPhone = phone
            displayedUnreadIDs = pendingIDs
            displayedBatchInteracted = false
        }
        removeUnread(pendingIDs)
    }

    func handleSMSViewAppeared(selectedPhone: String?) {
        viewingSMS = true
        setActiveConversation(selectedPhone)
    }

    func handleSMSViewDisappeared() {
        viewingSMS = false
        manualUnreadHoldPhone = nil
        displayedUnreadPhone = nil
        displayedUnreadIDs.removeAll()
        displayedBatchInteracted = false
    }

    func handleAppDidBecomeActive() {
        acknowledgeActiveConversationIfNeeded()
    }

    func handleAppDidResignActive() {
        manualUnreadHoldPhone = nil
        if displayedUnreadPhone != nil && !displayedUnreadIDs.isEmpty {
            displayedBatchInteracted = true
        }
    }

    func handleMainWindowHidden() {
        manualUnreadHoldPhone = nil
        displayedUnreadPhone = nil
        displayedUnreadIDs.removeAll()
        displayedBatchInteracted = false
    }

    func noteDisplayedUnreadInteracted(for phone: String) {
        guard displayedUnreadPhone == phone, !displayedUnreadIDs.isEmpty else { return }
        displayedBatchInteracted = true
    }

    func markConversationRead(_ phone: String, clearDisplayedDivider: Bool = false) {
        let ids = Set(
            items.lazy
                .filter { !$0.isOutgoing && $0.conversationKey == phone }
                .map(\.id)
        )
        removeUnread(ids)
        if manualUnreadHoldPhone == phone {
            manualUnreadHoldPhone = nil
        }
        if clearDisplayedDivider, displayedUnreadPhone == phone {
            displayedUnreadPhone = nil
            displayedUnreadIDs.removeAll()
            displayedBatchInteracted = false
        }
    }

    func markUnread(from anchor: SMSItem, in conversationMessages: [SMSItem], phone: String) {
        guard !anchor.isOutgoing else { return }
        let targetMessages: [SMSItem]
        if let anchorIndex = conversationMessages.firstIndex(where: { $0.id == anchor.id }) {
            let earlierIDs = Set(conversationMessages[..<anchorIndex].map(\.id))
            removeUnread(earlierIDs)
            targetMessages = Array(conversationMessages[anchorIndex...]).filter { !$0.isOutgoing }
        } else {
            targetMessages = [anchor]
        }
        let ids = targetMessages.map(\.id)
        guard !ids.isEmpty else { return }
        insertUnread(ids)
        if activeConversationPhone == phone {
            manualUnreadHoldPhone = phone
            displayedUnreadPhone = phone
            displayedUnreadIDs = Set(ids)
            displayedBatchInteracted = false
        }
    }

    func clearAllUnread() {
        unreadIDs.removeAll()
        unreadOrder.removeAll()
        defaults.removeObject(forKey: Self.unreadKey)
        manualUnreadHoldPhone = nil
        displayedUnreadPhone = nil
        displayedUnreadIDs.removeAll()
        displayedBatchInteracted = false
    }

    func removeTrackedMessageIDs(_ ids: Set<String>) {
        guard !ids.isEmpty else { return }
        removeUnread(ids)
        displayedUnreadIDs.subtract(ids)
        if displayedUnreadIDs.isEmpty {
            displayedUnreadPhone = nil
            displayedBatchInteracted = false
        }
    }

    private func insertUnread(_ ids: [String]) {
        var changed = false
        for id in ids where !unreadIDs.contains(id) {
            unreadIDs.insert(id)
            unreadOrder.append(id)
            changed = true
        }
        if unreadOrder.count > Self.maxTrackedIDs {
            let overflow = unreadOrder.count - Self.maxTrackedIDs
            for id in unreadOrder.prefix(overflow) {
                unreadIDs.remove(id)
            }
            unreadOrder.removeFirst(overflow)
            changed = true
        }
        if changed {
            defaults.set(unreadOrder, forKey: Self.unreadKey)
        }
    }

    private func removeUnread(_ ids: Set<String>) {
        guard !ids.isEmpty, !unreadIDs.isDisjoint(with: ids) else { return }
        unreadIDs.subtract(ids)
        unreadOrder.removeAll { ids.contains($0) }
        defaults.set(unreadOrder, forKey: Self.unreadKey)
    }

    private func postNotification(for item: SMSItem) {
        let content = UNMutableNotificationContent()
        content.title = item.sender ?? "新短信"
        content.body = String((item.content ?? "").prefix(300))
        content.sound = .default
        content.userInfo = ["sender": item.sender ?? ""]
        let request = UNNotificationRequest(
            identifier: "sms-" + UUID().uuidString,
            content: content,
            trigger: nil)
        UNUserNotificationCenter.current().add(request)
    }

    // MARK: - 通知点击

    /// 点击通知后打开短信页（由 AppDelegate 调用）
    func requestOpenSMS(sender: String?) {
        pendingOpenSender = (sender?.isEmpty ?? true) ? nil : sender
    }

    /// 通知已消费：短信页处理完打开请求后调用
    func consumeOpenRequest() {
        pendingOpenSender = nil
    }

    // MARK: - 删除

    func deleteMessage(_ item: SMSItem) async throws -> Bool {
        let request: SMSDeleteRequest
        if item.isFromModule {
            request = SMSDeleteRequest(
                id: item.backendID,
                storage: item.moduleStorage ?? "ME",
                index: item.moduleIndex ?? 0)
        } else {
            request = SMSDeleteRequest(
                id: item.backendID,
                sender: item.sender,
                content: item.content,
                timestamp: item.timestamp)
        }
        let result: SMSDeleteResult = try await APIClient().send(
            "api/sms/delete",
            body: request)
        if result.deleted {
            items.removeAll { $0.id == item.id }
            removeTrackedMessageIDs([item.id])
        }
        return result.deleted
    }

    func deleteMessages(from sender: String) async throws -> Int {
        let trimmed = sender.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !trimmed.isEmpty else { return 0 }
        let result: SMSDeleteSenderResult = try await APIClient().send(
            "api/sms/delete-sender",
            body: SMSDeleteSenderRequest(sender: trimmed))
        if result.deletedCount > 0 {
            let removedIDs = Set(
                items.lazy
                    .filter { $0.sender?.trimmingCharacters(in: .whitespacesAndNewlines) == trimmed }
                    .map(\.id)
            )
            items.removeAll {
                $0.sender?.trimmingCharacters(in: .whitespacesAndNewlines) == trimmed
            }
            removeTrackedMessageIDs(removedIDs)
        }
        return result.deletedCount
    }

    // MARK: - 调试：模拟通知

    /// 模拟一条新短信通知（走与真实短信相同的发送路径），返回结果描述
    func simulateNotification() async -> String {
        guard await ensureAuthorization() else {
            let settings = await UNUserNotificationCenter.current().notificationSettings()
            if settings.authorizationStatus == .denied {
                return "通知权限已被拒绝，请在系统设置中开启"
            }
            return "通知权限未授予"
        }
        let settings = await UNUserNotificationCenter.current().notificationSettings()
        // 已授权但横幅被关闭（静默）时提醒用户
        if settings.alertSetting == .disabled {
            return "通知已发送到通知中心，但横幅/提示被系统关闭，请点击\"打开通知设置\"将样式改为横幅"
        }
        let item = SMSItem(
            backendID: nil,
            sender: "+8613800000000",
            content: "这是一条模拟短信，用于测试通知功能。",
            code: nil,
            timestamp: Date(),
            moduleStorage: nil,
            moduleIndex: nil,
            archived: nil,
            direction: nil)
        postNotification(for: item)
        return "已发送模拟通知"
    }
}
