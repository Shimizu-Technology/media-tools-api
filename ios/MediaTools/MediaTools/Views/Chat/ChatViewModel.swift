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
    var input = ""
    var error: String?

    /// Counts history loads, so a slow one cannot undo a newer one.
    private var loadGeneration = 0
    /// The question being answered. The server does not have it yet.
    private var pendingQuestion: ChatMessage?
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
            refreshFailed = true
            return
        }
        messages = withPendingQuestion(response.messages)
        hasSupersededMessages = response.supersededMessages?.isEmpty == false
        keptIfLoadFails = nil
        refreshFailed = false
    }

    /// Keeps the question on screen when a load lands before its answer does.
    private func withPendingQuestion(_ loaded: [ChatMessage]) -> [ChatMessage] {
        guard let pendingQuestion else { return loaded }
        // The server may have saved the turn just before this load read it.
        // The same words asked earlier are already on screen, so they don't count.
        if let newest = loaded.last(where: { $0.role == "user" }),
           newest.content == pendingQuestion.content,
           !messages.contains(where: { $0.id == newest.id }) {
            return loaded
        }
        return loaded + [pendingQuestion]
    }

    func send() async {
        let text = question
        guard !text.isEmpty, !isSending else { return }

        let tempId = UUID().uuidString
        let asked = ChatMessage(id: tempId, role: "user", content: text, citations: nil)
        messages.append(asked)
        pendingQuestion = asked
        input = ""
        isSending = true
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
            isSending = false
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
                keptIfLoadFails = []
                await load()
                self.error = message
            } else {
                self.error = error.localizedDescription
            }
        }
    }
}
