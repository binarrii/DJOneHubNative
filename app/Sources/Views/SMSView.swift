import AppKit
import SwiftUI

/// 短信会话：左侧会话列表（按号码分组），右侧聊天界面
struct SMSView: View {
    @EnvironmentObject private var smsStore: SMSStore
    @EnvironmentObject private var attentionStore: AttentionStore
    @State private var showCompose = false
    @State private var showClearOptions = false
    @State private var selectedItem: SMSItem?
    @State private var selectedPhone: String?
    @State private var deleteTarget: SMSDeleteTarget?
    @State private var deleting = false
    @State private var deleteError: String?

    private var conversations: [Conversation] {
        Dictionary(grouping: smsStore.items) { $0.conversationKey }
            .map { Conversation(phone: $0.key, messages: $0.value.sorted { $0.timestamp < $1.timestamp }) }
            .sorted { $0.lastTimestamp > $1.lastTimestamp }
    }

    private var selectedConversation: Conversation? {
        guard let selectedPhone else { return nil }
        return conversations.first { $0.phone == selectedPhone }
    }

    var body: some View {
        VStack(spacing: 0) {
            toolbar
            Divider()
            HStack(spacing: 0) {
                conversationList
                Divider()
                conversationDetail
            }
        }
        .navigationTitle("短信")
        .onAppear {
            smsStore.handleSMSViewAppeared(selectedPhone: selectedPhone)
            attentionStore.markSMSViewed()
            smsStore.refresh()
            openPendingConversation()
        }
        .onDisappear {
            smsStore.handleSMSViewDisappeared()
        }
        .onChange(of: selectedPhone) { newPhone in
            smsStore.setActiveConversation(newPhone)
        }
        .onReceive(NotificationCenter.default.publisher(for: NSApplication.didBecomeActiveNotification)) { _ in
            smsStore.handleAppDidBecomeActive()
        }
        .onReceive(NotificationCenter.default.publisher(for: NSApplication.didResignActiveNotification)) { _ in
            smsStore.handleAppDidResignActive()
        }
        .onReceive(NotificationCenter.default.publisher(for: NSWindow.didBecomeKeyNotification)) { note in
            if let window = note.object as? NSWindow, !(window is NSPanel), window.parent == nil {
                smsStore.handleAppDidBecomeActive()
            }
        }
        .onChange(of: smsStore.pendingOpenSender) { sender in
            if sender != nil {
                openPendingConversation()
            }
        }
        .sheet(isPresented: $showCompose) { ComposeSMSView(onSent: { smsStore.refresh(force: true) }) }
        .sheet(item: $selectedItem) { item in
            SMSDetailView(item: item, onDelete: { deleted in
                if deleted {
                    selectedItem = nil
                    smsStore.refresh(force: true)
                }
            }, onReply: {
                selectedItem = nil
                selectedPhone = item.sender
                smsStore.refresh(force: true)
            })
        }
        .sheet(isPresented: $showClearOptions) {
            SMSClearView(onDone: { smsStore.refresh(force: true) })
        }
        .confirmationDialog(
            "确认删除？",
            isPresented: Binding(
                get: { deleteTarget != nil },
                set: { if !$0 { deleteTarget = nil } }),
            titleVisibility: .visible,
            presenting: deleteTarget
        ) { target in
            switch target {
            case .message(let item):
                Button("删除此短信", role: .destructive) {
                    performDelete(.message(item))
                }
                .disabled(deleting)
            case .conversation(let sender, let count):
                Button("删除全部 \(count) 条短信", role: .destructive) {
                    performDelete(.conversation(sender: sender, count: count))
                }
                .disabled(deleting)
            }
            Button("取消", role: .cancel) {}
        } message: { target in
            switch target {
            case .message:
                Text("这条短信将从实际存储位置删除，此操作不可撤销。")
            case .conversation(let sender, let count):
                Text("将删除与 \(sender) 的全部 \(count) 条短信，包括模块存储与本机归档。此操作不可撤销。")
            }
        }
        .alert(
            "删除失败",
            isPresented: Binding(
                get: { deleteError != nil },
                set: { if !$0 { deleteError = nil } })
        ) {
            Button("好", role: .cancel) { deleteError = nil }
        } message: {
            Text(deleteError ?? "未知错误")
        }
    }

    // MARK: - 工具栏

    private var toolbar: some View {
        HStack(spacing: 10) {
            Text("短信")
                .font(.headline)
            if let count = smsStore.status?.count {
                Text("\(count) 条").font(.callout).foregroundStyle(.secondary)
            }
            Spacer()
            if let error = smsStore.lastError, !error.isEmpty {
                Label(error, systemImage: "exclamationmark.triangle")
                    .font(.caption).foregroundStyle(.red)
                    .lineLimit(1)
            }
            Button("清空短信") {
                showClearOptions = true
            }
            Button {
                showCompose = true
            } label: {
                Label("新短信", systemImage: "square.and.pencil")
            }
            .buttonStyle(.borderedProminent)
            Button {
                smsStore.refresh(force: true)
            } label: {
                if smsStore.busy {
                    ProgressView().controlSize(.small)
                } else {
                    Image(systemName: "arrow.clockwise")
                }
            }
            .disabled(smsStore.busy)
            .help("重新扫描 SIM 卡与模块存储")
        }
        .padding(.horizontal, 16)
        .padding(.vertical, 10)
    }

    /// 点击通知后打开指定号码的会话
    private func openPendingConversation() {
        guard let sender = smsStore.pendingOpenSender else { return }
        selectedPhone = sender
        smsStore.setActiveConversation(sender)
        smsStore.consumeOpenRequest()
    }

    // MARK: - 会话列表

    private var conversationList: some View {
        List(selection: $selectedPhone) {
            ForEach(conversations) { conversation in
                let unreadCount = smsStore.unreadCount(for: conversation.phone)
                ConversationRow(
                    conversation: conversation,
                    unreadCount: unreadCount,
                    isSelected: selectedPhone == conversation.phone)
                    .tag(conversation.phone)
                    .contextMenu {
                        if unreadCount > 0 {
                            Button("标为已读") {
                                smsStore.markConversationRead(conversation.phone, clearDisplayedDivider: true)
                            }
                            if conversation.senderForDeletion != nil {
                                Divider()
                            }
                        } else if let latestIncoming = conversation.messages.last(where: { !$0.isOutgoing }) {
                            Button("标为未读") {
                                smsStore.markUnread(
                                    from: latestIncoming,
                                    in: conversation.messages,
                                    phone: conversation.phone)
                            }
                            if conversation.senderForDeletion != nil {
                                Divider()
                            }
                        }
                        if let sender = conversation.senderForDeletion {
                            Button("删除该号码的全部短信…", role: .destructive) {
                                deleteTarget = .conversation(
                                    sender: sender,
                                    count: conversation.messages.count)
                            }
                        }
                    }
            }
        }
        .listStyle(.inset)
        .frame(width: 240)
        .scrollIndicators(.visible)
    }

    // MARK: - 会话详情

    @ViewBuilder
    private var conversationDetail: some View {
        if let conversation = selectedConversation {
            ConversationDetailView(
                conversation: conversation,
                onOpenMessage: { selectedItem = $0 },
                onDeleteMessage: { deleteTarget = .message($0) },
                onDeleteConversation: { sender, count in
                    deleteTarget = .conversation(sender: sender, count: count)
                },
                onSent: { smsStore.refresh(force: true) })
        } else {
            VStack(spacing: 10) {
                Image(systemName: "message")
                    .font(.system(size: 40)).foregroundStyle(.tertiary)
                Text("选择一个会话查看短信")
                    .font(.callout).foregroundStyle(.secondary)
            }
            .frame(maxWidth: .infinity, maxHeight: .infinity)
        }
    }

    private func performDelete(_ target: SMSDeleteTarget) {
        guard !deleting else { return }
        deleting = true
        deleteTarget = nil
        Task {
            do {
                switch target {
                case .message(let item):
                    _ = try await smsStore.deleteMessage(item)
                    if selectedItem?.id == item.id {
                        selectedItem = nil
                    }
                case .conversation(let sender, _):
                    _ = try await smsStore.deleteMessages(from: sender)
                    if selectedPhone == sender {
                        selectedPhone = nil
                    }
                }
                deleting = false
                smsStore.refresh(force: true)
            } catch {
                deleting = false
                deleteError = error.localizedDescription
            }
        }
    }
}

private enum SMSDeleteTarget: Identifiable {
    case message(SMSItem)
    case conversation(sender: String, count: Int)

    var id: String {
        switch self {
        case .message(let item): return "message|\(item.id)"
        case .conversation(let sender, _): return "conversation|\(sender)"
        }
    }
}

/// 会话：按号码分组的短信（消息按时间正序，最新在底部）
struct Conversation: Identifiable {
    let phone: String
    var messages: [SMSItem]

    var id: String { phone }
    var lastMessage: SMSItem? { messages.last }
    var lastTimestamp: Date { messages.last?.timestamp ?? .distantPast }
    var senderForDeletion: String? {
        messages.compactMap(\.sender).first { !$0.trimmingCharacters(in: .whitespacesAndNewlines).isEmpty }
    }
}

struct ConversationRow: View {
    let conversation: Conversation
    let unreadCount: Int
    let isSelected: Bool

    private var hasUnread: Bool { unreadCount > 0 }

    var body: some View {
        HStack(alignment: .center, spacing: 10) {
            VStack(alignment: .leading, spacing: 3) {
                Text(conversation.phone)
                    .font(.headline)
                    .lineLimit(1)
                if let last = conversation.lastMessage {
                    HStack(spacing: 6) {
                        if last.isOutgoing {
                            Text("我：")
                                .foregroundStyle(.secondary)
                        }
                        Text(last.content ?? "")
                            .foregroundStyle(.secondary)
                            .lineLimit(1)
                    }
                    .font(.caption)
                }
            }
            Spacer(minLength: 6)
            VStack(alignment: .trailing, spacing: 5) {
                if hasUnread {
                    Circle()
                        .fill(isSelected ? Color.white : Color.blue)
                        .frame(width: 8, height: 8)
                        .transition(.scale.combined(with: .opacity))
                        .accessibilityHidden(true)
                }
                if let last = conversation.lastMessage {
                    Text(last.timestamp.formatted(date: .omitted, time: .shortened))
                        .font(.caption2)
                        .monospacedDigit()
                        .foregroundStyle(hasUnread && !isSelected ? .secondary : .tertiary)
                }
            }
        }
        .padding(.vertical, 4)
        .animation(.easeInOut(duration: 0.18), value: hasUnread)
        .accessibilityElement(children: .combine)
        .accessibilityValue(hasUnread ? "有 \(unreadCount) 条未读短信" : "")
    }
}

/// 聊天界面：气泡列表 + 输入框
struct ConversationDetailView: View {
    private static let unreadDividerScrollID = "sms-unread-messages-divider"
    private static let bottomScrollID = "sms-bottom-scroll-anchor"
    private static let scrollCoordinateSpace = "sms-conversation-scroll"
    private static let bottomContentMargin: CGFloat = 16

    @EnvironmentObject private var smsStore: SMSStore
    let conversation: Conversation
    let onOpenMessage: (SMSItem) -> Void
    let onDeleteMessage: (SMSItem) -> Void
    let onDeleteConversation: (String, Int) -> Void
    let onSent: () -> Void

    @State private var draft = ""
    @State private var sending = false
    @State private var hasOccludedMessagesBelow = false
    @State private var legacyViewportHeight: CGFloat = 0
    @State private var lastMessageCount = 0

    private var unreadIDs: Set<String> {
        smsStore.effectiveUnreadIDs(for: conversation.phone)
    }

    private var firstUnreadID: String? {
        conversation.messages.first(where: { !$0.isOutgoing && unreadIDs.contains($0.id) })?.id
    }

    var body: some View {
        let activeUnreadIDs = unreadIDs
        let dividerTargetID = firstUnreadID

        VStack(spacing: 0) {
            HStack {
                Text(conversation.phone)
                    .font(.headline)
                Spacer()
            }
            .padding(.horizontal, 16)
            .padding(.vertical, 10)

            Divider()

            ScrollViewReader { proxy in
                ScrollView {
                    VStack(spacing: 0) {
                        VStack(spacing: 8) {
                            ForEach(Array(conversation.messages.enumerated()), id: \.element.id) { index, item in
                                if item.id == dividerTargetID {
                                    UnreadMessagesDivider()
                                        .padding(.top, index == 0 ? 2 : 6)
                                        .padding(.bottom, 4)
                                        .id(Self.unreadDividerScrollID)
                                        .transition(.opacity)
                                }
                                MessageBubble(
                                    item: item,
                                    conversationSender: conversation.senderForDeletion,
                                    onOpen: {
                                        smsStore.noteDisplayedUnreadInteracted(for: conversation.phone)
                                        onOpenMessage(item)
                                    },
                                    onMarkUnread: item.isOutgoing ? nil : {
                                        smsStore.markUnread(
                                            from: item,
                                            in: conversation.messages,
                                            phone: conversation.phone)
                                    },
                                    onMarkRead: !activeUnreadIDs.isEmpty ? {
                                        smsStore.markConversationRead(conversation.phone, clearDisplayedDivider: true)
                                    } : nil,
                                    onDelete: { onDeleteMessage(item) },
                                    onDeleteConversation: { sender in
                                        onDeleteConversation(sender, conversation.messages.count)
                                    })
                                .id(item.id)
                            }
                        }
                        .background {
                            if #unavailable(macOS 15.0) {
                                LegacyScrollBottomVisibilityObserver(
                                    coordinateSpace: Self.scrollCoordinateSpace,
                                    viewportHeight: legacyViewportHeight,
                                    hasMessages: !conversation.messages.isEmpty)
                            }
                        }
                        .padding(.horizontal, 16)
                        .padding(.top, 16)
                        .padding(.bottom, Self.bottomContentMargin - 1)
                        .frame(maxWidth: .infinity)
                        .animation(.easeInOut(duration: 0.2), value: dividerTargetID)

                        Color.clear
                            .frame(height: 1)
                            .id(Self.bottomScrollID)
                    }
                    .frame(maxWidth: .infinity)
                }
                .scrollIndicators(.visible)
                .modifier(
                    ScrollBottomOcclusionModifier(
                        coordinateSpace: Self.scrollCoordinateSpace,
                        bottomMargin: Self.bottomContentMargin,
                        hasMessages: !conversation.messages.isEmpty,
                        legacyViewportHeight: $legacyViewportHeight,
                        hasOccludedMessagesBelow: $hasOccludedMessagesBelow
                    )
                )
                .overlay(alignment: .bottomTrailing) {
                    if hasOccludedMessagesBelow {
                        ScrollToBottomFloatingButton {
                            withAnimation(.easeInOut(duration: 0.24)) {
                                proxy.scrollTo(Self.bottomScrollID, anchor: .bottom)
                            }
                        }
                        .padding(.trailing, 22)
                        .padding(.bottom, 14)
                        .transition(
                            .opacity
                                .combined(with: .scale(scale: 0.86))
                                .combined(with: .move(edge: .bottom))
                        )
                    }
                }
                .animation(.easeOut(duration: 0.18), value: hasOccludedMessagesBelow)
                .onAppear {
                    scrollOnConversationEntry(proxy: proxy)
                }
                .onChange(of: conversation.id) { _ in
                    hasOccludedMessagesBelow = false
                    scrollOnConversationEntry(proxy: proxy)
                }
                .onChange(of: conversation.messages.count) { newCount in
                    let previousCount = lastMessageCount
                    lastMessageCount = newCount
                    if newCount > previousCount {
                        scrollToAppropriatePosition(proxy: proxy, animated: previousCount > 0)
                    }
                }
            }
            .background(Color(nsColor: .textBackgroundColor))

            Divider()

            HStack(spacing: 10) {
                TextField("短信内容", text: $draft)
                    .textFieldStyle(.roundedBorder)
                    .onSubmit { send() }
                Button {
                    send()
                } label: {
                    if sending {
                        ProgressView().controlSize(.small)
                    } else {
                        Label("发送", systemImage: "paperplane")
                    }
                }
                .buttonStyle(.borderedProminent)
                .disabled(sending || draft.isEmpty)
            }
            .padding(14)
        }
    }

    private func scrollOnConversationEntry(proxy: ScrollViewProxy) {
        let targetPhone = conversation.phone
        lastMessageCount = conversation.messages.count
        scrollToAppropriatePosition(proxy: proxy, animated: false)
        DispatchQueue.main.async {
            guard conversation.phone == targetPhone else { return }
            scrollToAppropriatePosition(proxy: proxy, animated: false)
        }
    }

    private func scrollToAppropriatePosition(proxy: ScrollViewProxy, animated: Bool) {
        let scrollAction = {
            if firstUnreadID != nil {
                proxy.scrollTo(Self.unreadDividerScrollID, anchor: .center)
            } else if !conversation.messages.isEmpty {
                proxy.scrollTo(Self.bottomScrollID, anchor: .bottom)
            }
        }
        if animated {
            withAnimation(.easeInOut(duration: 0.24)) {
                scrollAction()
            }
        } else {
            scrollAction()
        }
    }

    private func send() {
        let message = draft.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !message.isEmpty, !sending else { return }
        sending = true
        Task {
            do {
                let client = APIClient()
                let _: SMSSendResult = try await client.send(
                    "api/sms/send",
                    body: SMSSendRequest(phone: conversation.phone, message: message))
                await MainActor.run {
                    sending = false
                    draft = ""
                    smsStore.markConversationRead(conversation.phone, clearDisplayedDivider: true)
                    onSent()
                }
            } catch {
                await MainActor.run {
                    sending = false
                }
            }
        }
    }
}

private struct HasOccludedMessagesPreferenceKey: PreferenceKey {
    static var defaultValue = false

    static func reduce(value: inout Bool, nextValue: () -> Bool) {
        value = nextValue()
    }
}

private struct LegacyScrollBottomVisibilityObserver: View {
    let coordinateSpace: String
    let viewportHeight: CGFloat
    let hasMessages: Bool

    var body: some View {
        GeometryReader { geo in
            let isOccluded = hasMessages
                && viewportHeight > 0
                && geo.frame(in: .named(coordinateSpace)).maxY > viewportHeight + 1.5
            Color.clear
                .preference(key: HasOccludedMessagesPreferenceKey.self, value: isOccluded)
        }
    }
}

private struct ScrollBottomOcclusionModifier: ViewModifier {
    let coordinateSpace: String
    let bottomMargin: CGFloat
    let hasMessages: Bool
    @Binding var legacyViewportHeight: CGFloat
    @Binding var hasOccludedMessagesBelow: Bool

    func body(content: Content) -> some View {
        if #available(macOS 15.0, *) {
            content
                .onScrollGeometryChange(for: Bool.self) { geometry in
                    guard hasMessages,
                          geometry.containerSize.height > 0,
                          geometry.contentSize.height > geometry.containerSize.height + 1.5 else {
                        return false
                    }
                    let lastMessageBottomY = geometry.contentSize.height - bottomMargin
                    return lastMessageBottomY > geometry.visibleRect.maxY + 1.5
                } action: { _, isOccluded in
                    if hasOccludedMessagesBelow != isOccluded {
                        hasOccludedMessagesBelow = isOccluded
                    }
                }
        } else {
            content
                .coordinateSpace(name: coordinateSpace)
                .background(
                    GeometryReader { geo in
                        Color.clear
                            .onAppear {
                                legacyViewportHeight = geo.size.height
                            }
                            .onChange(of: geo.size.height) { newHeight in
                                legacyViewportHeight = newHeight
                            }
                    }
                )
                .onPreferenceChange(HasOccludedMessagesPreferenceKey.self) { isOccluded in
                    if hasOccludedMessagesBelow != isOccluded {
                        hasOccludedMessagesBelow = isOccluded
                    }
                }
        }
    }
}

/// 聊天区右下角浮动回底按钮：仅在下方存在未完整显示的消息时出现
private struct ScrollToBottomFloatingButton: View {
    let action: () -> Void

    var body: some View {
        Button(action: action) {
            Image(systemName: "arrow.down")
                .font(.system(size: 13, weight: .semibold))
        }
        .buttonStyle(ScrollToBottomButtonStyle())
        .help("跳转到最底部")
        .accessibilityLabel("跳转到最底部最新消息")
    }
}

private struct ScrollToBottomButtonStyle: ButtonStyle {
    @Environment(\.colorScheme) private var colorScheme
    @Environment(\.colorSchemeContrast) private var colorSchemeContrast
    @State private var isHovering = false

    private var strokeColor: Color {
        if isHovering {
            return Color.accentColor.opacity(colorSchemeContrast == .increased ? 0.65 : 0.45)
        }
        return Color(nsColor: .separatorColor)
    }

    func makeBody(configuration: Configuration) -> some View {
        configuration.label
            .foregroundStyle(isHovering ? Color.accentColor : Color.primary.opacity(0.82))
            .frame(width: 34, height: 34)
            .background {
                ZStack {
                    Circle()
                        .fill(.ultraThinMaterial)
                    Circle()
                        .fill(Color(nsColor: .controlBackgroundColor).opacity(colorScheme == .dark ? 0.82 : 0.88))
                    Circle()
                        .fill(Color.accentColor.opacity(isHovering ? 0.10 : 0))
                }
            }
            .overlay {
                Circle()
                    .strokeBorder(strokeColor, lineWidth: 1)
            }
            .shadow(
                color: Color.black.opacity(colorScheme == .dark ? 0.28 : 0.09),
                radius: 5,
                x: 0,
                y: 2
            )
            .scaleEffect(configuration.isPressed ? 0.93 : 1.0)
            .animation(.easeOut(duration: 0.14), value: configuration.isPressed)
            .animation(.easeOut(duration: 0.14), value: isHovering)
            .contentShape(Circle())
            .onHover { hovering in
                isHovering = hovering
            }
    }
}

/// 未读消息分隔线：两侧渐变细线 + 居中柔和胶囊标签
private struct UnreadMessagesDivider: View {
    @Environment(\.colorScheme) private var colorScheme
    @Environment(\.colorSchemeContrast) private var colorSchemeContrast

    private var isHighContrast: Bool {
        colorSchemeContrast == .increased
    }

    private var lineNearOpacity: Double {
        if isHighContrast { return 0.72 }
        return colorScheme == .dark ? 0.48 : 0.38
    }

    private var lineMidOpacity: Double {
        if isHighContrast { return 0.36 }
        return colorScheme == .dark ? 0.20 : 0.14
    }

    private var pillFillOpacity: Double {
        if isHighContrast { return colorScheme == .dark ? 0.24 : 0.14 }
        return colorScheme == .dark ? 0.15 : 0.08
    }

    private var pillStrokeOpacity: Double {
        if isHighContrast { return 0.65 }
        return colorScheme == .dark ? 0.34 : 0.22
    }

    var body: some View {
        HStack(spacing: 10) {
            LinearGradient(
                colors: [
                    Color.accentColor.opacity(0),
                    Color.accentColor.opacity(lineMidOpacity),
                    Color.accentColor.opacity(lineNearOpacity),
                ],
                startPoint: .leading,
                endPoint: .trailing
            )
            .frame(height: 1)

            HStack(spacing: 5.5) {
                ZStack {
                    Circle()
                        .fill(Color.accentColor.opacity(colorScheme == .dark ? 0.26 : 0.18))
                        .frame(width: 9, height: 9)
                    Circle()
                        .fill(Color.accentColor)
                        .frame(width: 4.5, height: 4.5)
                }

                Text("以下为未读消息")
                    .font(.caption.weight(.medium))
                    .tracking(0.3)
            }
            .foregroundStyle(Color.accentColor)
            .padding(.horizontal, 11)
            .padding(.vertical, 3.5)
            .background {
                ZStack {
                    Capsule(style: .continuous)
                        .fill(Color(nsColor: .textBackgroundColor))
                    Capsule(style: .continuous)
                        .fill(Color.accentColor.opacity(pillFillOpacity))
                }
            }
            .overlay {
                Capsule(style: .continuous)
                    .strokeBorder(Color.accentColor.opacity(pillStrokeOpacity), lineWidth: 1)
            }
            .fixedSize()

            LinearGradient(
                colors: [
                    Color.accentColor.opacity(lineNearOpacity),
                    Color.accentColor.opacity(lineMidOpacity),
                    Color.accentColor.opacity(0),
                ],
                startPoint: .leading,
                endPoint: .trailing
            )
            .frame(height: 1)
        }
        .padding(.horizontal, 6)
        .frame(maxWidth: 560)
        .frame(maxWidth: .infinity)
        .accessibilityElement(children: .ignore)
        .accessibilityLabel("未读消息分隔线，以下为未读消息")
    }
}

/// 聊天气泡
struct MessageBubble: View {
    let item: SMSItem
    let conversationSender: String?
    let onOpen: () -> Void
    var onMarkUnread: (() -> Void)? = nil
    var onMarkRead: (() -> Void)? = nil
    let onDelete: () -> Void
    let onDeleteConversation: (String) -> Void

    private var isOutgoing: Bool { item.isOutgoing }

    var body: some View {
        HStack {
            if isOutgoing {
                Spacer(minLength: 60)
            }
            VStack(alignment: isOutgoing ? .trailing : .leading, spacing: 3) {
                Text(item.content ?? "")
                    .font(.callout)
                    .textSelection(.enabled)
                HStack(spacing: 6) {
                    if let code = item.code, !code.isEmpty {
                        Text("验证码 \(code)")
                            .font(.caption2.bold())
                            .padding(.horizontal, 5).padding(.vertical, 1)
                            .background(Capsule().fill(Color.orange.opacity(0.25)))
                            .foregroundStyle(.orange)
                    }
                    Text(item.timestamp.formatted(date: .omitted, time: .shortened))
                        .font(.caption2)
                        .opacity(0.7)
                }
            }
            .padding(.horizontal, 12)
            .padding(.vertical, 8)
            .background(
                RoundedRectangle(cornerRadius: 14)
                    .fill(isOutgoing ? Color.accentColor : Color(nsColor: .controlBackgroundColor)))
            .foregroundStyle(isOutgoing ? .white : .primary)
            .overlay(
                RoundedRectangle(cornerRadius: 14)
                    .stroke(isOutgoing ? Color.clear : Color(nsColor: .separatorColor), lineWidth: 1))
            .contentShape(Rectangle())
            .onTapGesture { onOpen() }
            .help("查看详情")
            if !isOutgoing {
                Spacer(minLength: 60)
            }
        }
        .frame(maxWidth: 560)
        .frame(maxWidth: .infinity)
        .contextMenu {
            Button("查看详情") {
                onOpen()
            }

            if let onMarkUnread {
                Button("标为未读") {
                    onMarkUnread()
                }
            }

            if let onMarkRead {
                Button("标为已读") {
                    onMarkRead()
                }
            }

            Divider()

            Button("删除此短信…", role: .destructive) {
                onDelete()
            }

            if let conversationSender {
                Button("删除该号码的全部短信…", role: .destructive) {
                    onDeleteConversation(conversationSender)
                }
            }
        }
    }
}

/// 短信详情弹窗：查看内容 + 回复 + 逐条删除
struct SMSDetailView: View {
    @Environment(\.dismiss) private var dismiss
    @EnvironmentObject private var smsStore: SMSStore
    let item: SMSItem
    let onDelete: (Bool) -> Void
    let onReply: () -> Void

    @State private var deleting = false
    @State private var errorMessage: String?
    @State private var showingDeleteConfirm = false
    @State private var showReply = false

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            HStack {
                Text("短信详情").font(.headline)
                Spacer()
                Button("关闭") { dismiss() }
                    .keyboardShortcut(.cancelAction)
            }

            HStack(spacing: 10) {
                Text("发送者").foregroundStyle(.secondary).frame(width: 60, alignment: .leading)
                Text(item.sender ?? "未知号码").textSelection(.enabled)
                Spacer()
                if let code = item.code, !code.isEmpty {
                    Text("验证码 \(code)")
                        .font(.caption.bold())
                        .padding(.horizontal, 6).padding(.vertical, 2)
                        .background(Capsule().fill(Color.orange.opacity(0.2)))
                        .foregroundStyle(.orange)
                }
            }
            .font(.callout)

            HStack(spacing: 10) {
                Text("时间").foregroundStyle(.secondary).frame(width: 60, alignment: .leading)
                Text(item.timestamp.formatted(date: .long, time: .standard)).textSelection(.enabled)
                Spacer()
            }
            .font(.callout)

            if item.isFromModule {
                HStack(spacing: 10) {
                    Text("存储位置").foregroundStyle(.secondary).frame(width: 60, alignment: .leading)
                    Text(item.moduleStorage == "SM" ? "SIM 卡（SM）" : "模块存储（ME）")
                        .font(.callout)
                    Text("索引 \(item.moduleIndex ?? 0)")
                        .font(.caption).foregroundStyle(.secondary)
                    Spacer()
                }
            } else if item.isArchived {
                HStack(spacing: 10) {
                    Text("存储位置").foregroundStyle(.secondary).frame(width: 60, alignment: .leading)
                    Text("本机存储")
                        .font(.callout)
                    Text(item.moduleStorage == "SM" ? "（原来自 SIM 卡）" : item.moduleStorage == "ME" ? "（原来自模块存储）" : "")
                        .font(.caption).foregroundStyle(.secondary)
                    Spacer()
                }
            }

            Divider()
            Text("内容").foregroundStyle(.secondary).font(.caption)
            ScrollView {
                Text(item.content ?? "")
                    .font(.body)
                    .textSelection(.enabled)
                    .frame(maxWidth: .infinity, alignment: .leading)
            }
            .frame(maxHeight: .infinity)

            if let errorMessage {
                Text(errorMessage).font(.caption).foregroundStyle(.red)
            }

            HStack {
                Button {
                    showReply = true
                } label: {
                    Label("回复", systemImage: "arrowshape.turn.up.left")
                }
                .disabled(deleting)
                Spacer()
                Button("删除此短信", role: .destructive) {
                    showingDeleteConfirm = true
                }
                .buttonStyle(.borderedProminent)
                .disabled(deleting)
            }
        }
        .padding(20)
        .frame(width: 480, height: 400)
        .sheet(isPresented: $showReply) {
            ComposeSMSView(initialPhone: item.sender ?? "", onSent: {
                showReply = false
                onReply()
            })
        }
        .confirmationDialog("删除此短信？", isPresented: $showingDeleteConfirm, titleVisibility: .visible) {
            Button("删除", role: .destructive) { delete() }
            Button("取消", role: .cancel) {}
        } message: {
            Text(deleteMessage)
        }
    }

    private var deleteMessage: String {
        if item.isFromModule {
            return "将从\(item.moduleStorage == "SM" ? "SIM 卡" : "模块存储")中删除，不可恢复。"
        }
        if item.isArchived {
            return "将从本机存储中删除，不可恢复。"
        }
        return "将删除本机缓存中的这条记录。"
    }

    private func delete() {
        deleting = true
        Task {
            do {
                let deleted = try await smsStore.deleteMessage(item)
                deleting = false
                onDelete(deleted)
            } catch {
                deleting = false
                errorMessage = "删除失败：\(error.localizedDescription)"
            }
        }
    }
}

/// 清空短信存储：SIM 卡 / 模块 / 本机 可多选
struct SMSClearView: View {
    @Environment(\.dismiss) private var dismiss
    @EnvironmentObject private var smsStore: SMSStore
    let onDone: () -> Void

    @State private var clearSM = false
    @State private var clearME = false
    @State private var clearLocal = false
    @State private var clearing = false
    @State private var errorMessage: String?

    private var nothingSelected: Bool {
        !clearSM && !clearME && !clearLocal
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            Text("清空短信存储").font(.headline)
            Text("选择要清空的存储位置，可多选。删除后不可恢复。")
                .font(.caption).foregroundStyle(.secondary)

            VStack(alignment: .leading, spacing: 12) {
                Toggle("SIM 卡存储（SM）", isOn: $clearSM)
                Toggle("模块存储（ME）", isOn: $clearME)
                Toggle("本机存储（已保存的短信）", isOn: $clearLocal)
            }

            if let errorMessage {
                Text(errorMessage).font(.callout).foregroundStyle(.red)
            }

            HStack {
                Button("取消") { dismiss() }
                    .keyboardShortcut(.cancelAction)
                Spacer()
                Button {
                    clear()
                } label: {
                    if clearing {
                        ProgressView().controlSize(.small)
                    } else {
                        Text("清空")
                    }
                }
                .buttonStyle(.borderedProminent)
                .keyboardShortcut(.defaultAction)
                .disabled(clearing || nothingSelected)
            }
        }
        .padding(20)
        .frame(width: 400)
    }

    private func clear() {
        clearing = true
        Task {
            do {
                let client = APIClient()
                let _: SMSClearResult = try await client.send(
                    "api/sms/clear",
                    body: SMSClearRequest(sm: clearSM, me: clearME, local: clearLocal))
                if clearSM && clearME && clearLocal {
                    smsStore.clearAllUnread()
                }
                clearing = false
                onDone()
                dismiss()
            } catch {
                clearing = false
                errorMessage = "清空失败：\(error.localizedDescription)"
            }
        }
    }
}

/// 发送短信
struct ComposeSMSView: View {
    @Environment(\.dismiss) private var dismiss
    let onSent: () -> Void

    @State private var phone: String
    @State private var message = ""
    @State private var sending = false
    @State private var resultMessage: String?

    init(initialPhone: String = "", onSent: @escaping () -> Void) {
        self.onSent = onSent
        _phone = State(initialValue: initialPhone)
    }

    var body: some View {
        VStack(alignment: .leading, spacing: 14) {
            Text("发送短信").font(.headline)
            TextField("收件人号码（国际号码如 +86138XXXXXXXX）", text: $phone)
                .textFieldStyle(.roundedBorder)
            TextEditor(text: $message)
                .font(.body)
                .frame(minHeight: 120)
                .overlay(RoundedRectangle(cornerRadius: 6).stroke(Color(nsColor: .separatorColor)))
                .onChange(of: message) { newValue in
                    if newValue.count > 300 {
                        message = String(newValue.prefix(300))
                    }
                }
            Text("\(message.count)/300")
                .font(.caption).foregroundStyle(.secondary)
                .frame(maxWidth: .infinity, alignment: .trailing)

            if let resultMessage {
                Text(resultMessage)
                    .font(.callout)
                    .foregroundStyle(resultMessage.contains("成功") ? .green : .red)
            }

            HStack {
                Button("取消") { dismiss() }
                    .keyboardShortcut(.cancelAction)
                Spacer()
                Button {
                    send()
                } label: {
                    if sending {
                        ProgressView().controlSize(.small)
                    } else {
                        Text("发送")
                    }
                }
                .buttonStyle(.borderedProminent)
                .keyboardShortcut(.defaultAction)
                .disabled(sending || phone.isEmpty || message.isEmpty)
            }
        }
        .padding(20)
        .frame(width: 460)
    }

    private func send() {
        sending = true
        Task {
            do {
                let client = APIClient()
                let result: SMSSendResult = try await client.send(
                    "api/sms/send",
                    body: SMSSendRequest(phone: phone, message: message))
                await MainActor.run {
                    sending = false
                    resultMessage = result.sent
                        ? "发送成功（\(result.segments ?? 1) 段）"
                        : "发送失败"
                }
                if result.sent {
                    try? await Task.sleep(nanoseconds: 300_000_000)
                    onSent()
                    dismiss()
                }
            } catch {
                await MainActor.run {
                    sending = false
                    resultMessage = "发送失败：\(error.localizedDescription)"
                }
            }
        }
    }
}
