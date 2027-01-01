import Foundation
import Observation

/// One conversation about a recording, document or collection.
@MainActor
@Observable
final class ChatViewModel {
    private(set) var messages: [ChatMessage] = []
    private(set) var isSending = false
    var input = ""
    var error: String?

    /// Counts history loads, so a slow one cannot undo a newer one.
    private var loadGeneration = 0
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
        // A failure looks like an empty conversation, and asking still works.
        guard let response = try? await loadHistory(), generation == loadGeneration else { return }
        messages = response.messages
    }

    func send() async {
        let text = question
        guard !text.isEmpty, !isSending else { return }

        let tempId = UUID().uuidString
        messages.append(ChatMessage(id: tempId, role: "user", content: text, citations: nil))
        input = ""
        isSending = true
        defer { isSending = false }

        do {
            let response = try await ask(text)
            // Remove the optimistic user message, then append the real pair
            messages.removeAll { $0.id == tempId }
            messages.append(contentsOf: response.messages)
            isSending = false
            // A load that began before this answer does not know about it, and
            // a recording may have been replaced since the last one.
            await load()
        } catch {
            // Hand the message back so a failed send never loses what was typed.
            messages.removeAll { $0.id == tempId }
            if input.isEmpty {
                input = text
            }
            if case APIError.httpError(_, "source_changed", let message) = error {
                // The answers on screen describe the replaced transcript. Clear
                // them first, so none of them stays if the reload fails.
                messages = []
                await load()
                self.error = message
            } else {
                self.error = error.localizedDescription
            }
        }
    }
}
