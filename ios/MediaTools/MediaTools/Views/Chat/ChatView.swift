import SwiftUI

struct ChatView: View {
    let onCitationTap: ((Citation) -> Void)?
    @Environment(\.openURL) private var openURL

    private let announce: (String) -> Void
    @State private var model: ChatViewModel
    /// Whether the end was the last thing scrolled to, and not by hand.
    @State private var keepsEndInView = false
    @State private var readerIsDragging = false
    @State private var reportTarget: AIContentReportTarget?

    init(itemType: String, itemId: String, onCitationTap: ((Citation) -> Void)? = nil) {
        let service = MediaToolsService.shared
        self.init(
            model: ChatViewModel(
                loadHistory: { try await service.getChatHistory(itemType: itemType, itemId: itemId) },
                ask: { try await service.chat(itemType: itemType, itemId: itemId, message: $0) }
            ),
            onCitationTap: onCitationTap
        )
    }

    init(
        model: ChatViewModel,
        onCitationTap: ((Citation) -> Void)? = nil,
        announce: @escaping (String) -> Void = {
            UIAccessibility.post(notification: .announcement, argument: $0)
        }
    ) {
        self.onCitationTap = onCitationTap
        self.announce = announce
        _model = State(initialValue: model)
    }

    var body: some View {
        VStack(spacing: 0) {
            // Messages
            ScrollViewReader { proxy in
                ScrollView {
                    // Not lazy: with long answers, LazyVStack never finished its
                    // layout after the second one and froze the app. The server
                    // sends at most 100 messages.
                    VStack(spacing: 16) {
                        if model.hasSupersededMessages {
                            SupersededAnswersNote()
                        }

                        ForEach(model.messages, id: \.stableId) { message in
                            ChatBubble(
                                message: message,
                                onCitationTap: openCitation,
                                onReport: beginReport
                            )
                                .id(message.stableId)
                        }

                        if model.isSending {
                            ProgressNote(text: model.isCheckingEarlierAnswers ? "Checking earlier answers…" : "Thinking…")
                                .id("loading")
                        }

                        if model.refreshFailed {
                            RefreshFailedNote { await model.load() }
                                .id(Self.refreshFailedID)
                        }
                    }
                    .readingMeasure()
                    .pageMargin()
                    .padding(.vertical)
                }
                .onChange(of: model.messages.count) {
                    scroll(proxy, to: model.messages.last?.stableId)
                }
                // Earlier answers just left the screen, so the reason must be on it.
                // A count, because a second failure in a row hides answers again.
                .onChange(of: model.failedRefreshes) {
                    scroll(proxy, to: Self.refreshFailedID)
                    announce(RefreshFailedNote.message)
                }
                // The keyboard can come up during or after a scroll to the end and
                // cover what it just showed. SwiftUI leaves the offset alone then,
                // even with a default scroll anchor or a scroll position (#198).
                .onScrollGeometryChange(for: CGFloat.self) { $0.containerSize.height } action: { _, _ in
                    guard keepsEndInView else { return }
                    scroll(proxy, to: model.refreshFailed ? Self.refreshFailedID : model.messages.last?.stableId)
                }
                .onScrollPhaseChange { _, phase in
                    switch phase {
                    case .interacting:
                        readerIsDragging = true
                        keepsEndInView = false
                    case .idle, .decelerating:
                        readerIsDragging = false
                    default:
                        // A scroll of our own during a drag reports `.animating`
                        // while the finger is still down.
                        break
                    }
                }
            }

            Hairline()

            ChatComposer(model: model)
        }
        .background(Theme.background)
        .task { await model.load() }
        .sheet(item: $reportTarget) { target in
            AIContentReportSheet(target: target)
        }
        .alert("Couldn't send message", isPresented: Binding(
            get: { model.error != nil },
            set: { if !$0 { model.error = nil } }
        )) {
            Button("OK", role: .cancel) { model.error = nil }
        } message: {
            Text(model.error ?? "Please try again.")
        }
    }

    private static let refreshFailedID = "refresh-failed"

    private func scroll(_ proxy: ScrollViewProxy, to id: String?) {
        // A drag goes on after this scroll, and where it ends is the reader's choice.
        keepsEndInView = !readerIsDragging
        withMotion(Theme.quick) { proxy.scrollTo(id, anchor: .bottom) }
    }

    private func openCitation(_ citation: Citation) {
        if let onCitationTap {
            onCitationTap(citation)
            return
        }

        var components = URLComponents(
            string: "\(Configuration.webAppURL)/app/items/\(citation.itemType)/\(citation.itemId)"
        )
        var queryItems: [URLQueryItem] = []
        if let startMs = citation.startMs {
            queryItems.append(URLQueryItem(name: "t", value: String(startMs / 1_000)))
        }
        if let pageNumber = citation.pageNumber {
            queryItems.append(URLQueryItem(name: "page", value: String(pageNumber)))
        }
        components?.queryItems = queryItems
        if let url = components?.url {
            openURL(url)
        }
    }

    private func beginReport(_ message: ChatMessage) {
        guard !message.role.isEmpty,
              message.role == "assistant",
              let messageID = message.id
        else { return }
        reportTarget = AIContentReportTarget(targetType: .chatMessage, targetId: messageID)
    }
}

// MARK: - Composer

/// A view of its own, so that typing redraws only this bar. The conversation is
/// laid out whole, and drawing it again for each letter would slow typing down.
private struct ChatComposer: View {
    @Bindable var model: ChatViewModel
    @Environment(AIProcessingConsentManager.self) private var aiProcessingConsent
    @FocusState private var inputFocused: Bool

    var body: some View {
        HStack(alignment: .bottom, spacing: 8) {
            TextField("Ask about this", text: $model.input, axis: .vertical)
                .lineLimit(1...4)
                .focused($inputFocused)
                // Leave the composer available for restoring a failed question.
                .disabled(model.isSending)
                .submitLabel(.send)
                .onSubmit { Task { await send() } }
                .padding(.horizontal, 16)
                .padding(.vertical, 10)
                .frame(minHeight: 44)
                .background(Theme.surface, in: RoundedRectangle(cornerRadius: 22, style: .continuous))
                .overlay {
                    RoundedRectangle(cornerRadius: 22, style: .continuous)
                        .stroke(Theme.fieldBorder, lineWidth: 1)
                }

            Button {
                Task { await send() }
            } label: {
                Image(systemName: "arrow.up")
                    .font(.subheadline.weight(.semibold))
                    .dynamicTypeSize(...DynamicTypeSize.xxLarge)
                    .foregroundStyle(Theme.onAccent)
                    .frame(width: 44, height: 44)
                    .background(Theme.accentFill, in: Circle())
                    .opacity(model.input.isEmpty || model.isSending ? 0.45 : 1)
            }
            .buttonStyle(PressFeedbackButtonStyle())
            .disabled(model.input.isEmpty || model.isSending)
            .accessibilityLabel("Send")
            .accessibilityIdentifier("chat.send")
        }
        .pageMargin()
        .padding(.vertical, 8)
        .barBackground()
        .onAppear { inputFocused = true }
    }

    private func send() async {
        let text = model.question
        guard !text.isEmpty else { return }
        guard await aiProcessingConsent.requestPermission() else { return }
        // The composer stays editable while consent is being asked for.
        guard !model.isSending, model.question == text else { return }
        Haptics.light()
        await model.send()
    }
}

// MARK: - Notes

/// Explains why an old conversation can look empty.
struct SupersededAnswersNote: View {
    var body: some View {
        Text("Earlier answers may be out of date, so they aren’t shown here. Ask again, or read them on the web.")
            .font(.footnote)
            .foregroundStyle(Theme.textSecondary)
            .fixedSize(horizontal: false, vertical: true)
            .frame(maxWidth: .infinity, alignment: .leading)
            .accessibilityIdentifier("chat.superseded")
    }
}

struct RefreshFailedNote: View {
    static let message = "Couldn’t refresh the conversation. Earlier answers aren’t shown until it loads."

    let onRetry: () async -> Void
    @State private var isRetrying = false

    var body: some View {
        VStack(alignment: .leading, spacing: 0) {
            InlineError(Self.message)
            Button {
                isRetrying = true
                Task {
                    await onRetry()
                    isRetrying = false
                }
            } label: {
                HStack(spacing: 8) {
                    if isRetrying { ProgressView() }
                    Text(isRetrying ? "Refreshing…" : "Try again")
                }
            }
            .buttonStyle(QuietButtonStyle())
            .disabled(isRetrying)
            .accessibilityIdentifier("chat.refresh")
        }
    }
}

// MARK: - Chat Bubble

struct ChatBubble: View {
    let message: ChatMessage
    let onCitationTap: (Citation) -> Void
    let onReport: (ChatMessage) -> Void

    private var isUser: Bool { message.role == "user" }

    var body: some View {
        if isUser {
            HStack {
                Spacer(minLength: 48)
                Text(message.content)
                    .font(.body)
                    .foregroundStyle(Theme.onAccent)
                    .padding(.horizontal, 14)
                    .padding(.vertical, 10)
                    .background(
                        Theme.accentFill,
                        in: RoundedRectangle(cornerRadius: Theme.radiusLarge, style: .continuous)
                    )
                    .textSelection(.enabled)
            }
        } else {
            // An answer reads like the rest of the page, not like a message bubble.
            VStack(alignment: .leading, spacing: 2) {
                Text(message.content)
                    .readingText()
                    .textSelection(.enabled)
                    .frame(maxWidth: .infinity, alignment: .leading)

                HStack(spacing: 8) {
                    if let citations = message.citations, !citations.isEmpty {
                        CitationChips(citations: citations, onTap: onCitationTap)
                    }
                    Spacer(minLength: 0)
                    if message.id != nil {
                        // App Review expects AI reporting to be findable. It sits one
                        // tap away on every answer without interrupting the reading.
                        Menu {
                            Button {
                                onReport(message)
                            } label: {
                                Label("Report Response", systemImage: "flag")
                            }
                        } label: {
                            Image(systemName: "ellipsis")
                                .font(.footnote)
                                .foregroundStyle(Theme.textSecondary)
                                .frame(width: 44, height: 44)
                                .contentShape(Rectangle())
                        }
                        .accessibilityLabel("Response actions")
                        .accessibilityHint("Includes reporting this AI response")
                    }
                }
            }
        }
    }
}
