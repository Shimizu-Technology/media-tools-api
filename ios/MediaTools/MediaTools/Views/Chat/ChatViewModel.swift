import Foundation
import Observation

/// One conversation about a recording, document or collection.
@MainActor
@Observable
final class ChatViewModel {
    private(set) var messages: [ChatMessage] = []
    private(set) var isSending = false
    /// The server set aside answers that may be out of date.
    private(set) var hasSupersededMessages = false
    /// Earlier answers left the screen because nobody could check them.
    private(set) var refreshFailed = false
    /// Counts those failures, so a second one in a row is noticed too.
    private(set) var failedRefreshes = 0
    var input = ""
    var error: String?

    /// Counts history loads, so a slow one cannot undo a newer one.
    private var loadGeneration = 0
    /// The question being answered. The server does not have it yet.
    private var pendingQuestion: ChatMessage?
    /// The questions already saved when the pending one was sent, or `nil` when
    /// the history was not on screen to tell.
    private var questionsBeforeSending: Set<String>?
    private var historyIsShown = false
    /// What stays on screen if the next load fails: the turn returned since the
    /// last successful load, or nothing after a replaced transcript. `nil` means
    /// that everything on screen has been checked.
    private var keptIfLoadFails: [ChatMessage]?
    private let loadHistory: () async throws -> ChatResponse
    private let ask: (String) async throws -> ChatResponse

    init(
        loadHistory: @escaping () async throws -> ChatResponse,
        ask: @escaping (String) async throws -> ChatResponse
    ) {
        self.loadHistory = loadHistory
        self.ask = ask
    }

    /// The answer is here, and the earlier ones are being checked against it.
    var isCheckingEarlierAnswers: Bool { isSending && pendingQuestion == nil }

    /// What Send would ask.
    var question: String { input.trimmingCharacters(in: .whitespacesAndNewlines) }

    func load() async {
        loadGeneration += 1
        let generation = loadGeneration
        let response = try? await loadHistory()
        guard generation == loadGeneration else { return }
        guard let response else {
            // A failed first load looks like an empty conversation, and asking
            // still works. After an answer, the earlier ones may describe a
            // replaced recording, so they go.
            guard let kept = keptIfLoadFails else { return }
            messages = kept + [pendingQuestion].compactMap { $0 }
            // What is left no longer shows which questions were asked before.
            historyIsShown = false
            refreshFailed = true
            failedRefreshes += 1
            return
        }
        messages = withPendingQuestion(response.messages)
        hasSupersededMessages = response.supersededMessages?.isEmpty == false
        keptIfLoadFails = nil
        historyIsShown = true
        refreshFailed = false
    }

    /// Keeps the question on screen when a load lands before its answer does.
    private func withPendingQuestion(_ loaded: [ChatMessage]) -> [ChatMessage] {
        guard let pendingQuestion else { return loaded }
        // The server may have saved the turn just before this load read it.
        // The same words may also have been asked before, and only the questions
        // known when this one was sent can tell the two apart.
        if let questionsBeforeSending,
           let newest = loaded.last(where: { $0.role == "user" }),
           newest.content == pendingQuestion.content,
           let id = newest.id, !questionsBeforeSending.contains(id) {
            return loaded
        }
        return loaded + [pendingQuestion]
    }

    func send() async {
        let text = question
        guard !text.isEmpty, !isSending else { return }

        let tempId = UUID().uuidString
        let asked = ChatMessage(id: tempId, role: "user", content: text, citations: nil)
        questionsBeforeSending = historyIsShown
            ? Set(messages.filter { $0.role == "user" }.compactMap(\.id))
            : nil
        messages.append(asked)
        pendingQuestion = asked
        input = ""
        isSending = true
        // Held until the history has been read again. Released earlier, a second
        // question could start and this send would end its progress.
        defer { isSending = false }

        do {
            let response = try await ask(text)
            // Swap the optimistic question for the saved pair, which a load may
            // already have brought in.
            pendingQuestion = nil
            let saved = Set(response.messages.compactMap(\.id))
            messages.removeAll { $0.id == tempId || $0.id.map(saved.contains) == true }
            messages.append(contentsOf: response.messages)
            keptIfLoadFails = response.messages
            // A load that began before this answer does not know about it, and
            // a recording may have been replaced since the last one.
            await load()
        } catch {
            // Hand the message back so a failed send never loses what was typed.
            pendingQuestion = nil
            messages.removeAll { $0.id == tempId }
            if input.isEmpty {
                input = text
            }
            if case APIError.httpError(_, "source_changed", let message) = error {
                // The answers on screen describe the replaced transcript. Clear
                // them first, so none of them stays if the reload fails.
                messages = []
                historyIsShown = false
                keptIfLoadFails = []
                await load()
                self.error = message
            } else if case APIError.httpError(_, "provider_out_of_credits", let message) = error {
                // Written for people, so leave out the "HTTP 503" prefix.
                self.error = message
            } else {
                self.error = error.localizedDescription
            }
        }
    }
}
