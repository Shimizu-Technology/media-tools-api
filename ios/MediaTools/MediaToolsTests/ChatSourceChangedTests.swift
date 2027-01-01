import XCTest
@testable import MediaTools

/// The server refuses an answer when the transcript was replaced meanwhile.
/// Every answer already on screen came from the old words too (#151).
@MainActor
final class ChatSourceChangedTests: XCTestCase {
    private let refusal = "This recording's transcript changed while your question was being answered. Ask again to use the new transcript."

    private func message(_ id: String, _ role: String, _ content: String) -> ChatMessage {
        ChatMessage(id: id, role: role, content: content, citations: nil)
    }

    private func sourceChanged() -> APIError {
        .httpError(statusCode: 409, code: "source_changed", message: refusal)
    }

    func testAReplacedTranscriptClearsOldAnswersAndKeepsTheQuestion() async {
        var history = [message("1", "user", "When?"), message("2", "assistant", "Monday")]
        let chat = ChatViewModel(
            loadHistory: { ChatResponse(messages: history) },
            ask: { _ in
                history = [self.message("3", "user", "Who?"), self.message("4", "assistant", "Ana")]
                throw self.sourceChanged()
            }
        )
        await chat.load()
        XCTAssertEqual(chat.messages.map(\.content), ["When?", "Monday"])

        chat.input = " And where? "
        await chat.send()

        XCTAssertEqual(chat.messages.map(\.content), ["Who?", "Ana"])
        XCTAssertEqual(chat.input, "And where?")
        XCTAssertEqual(chat.error, refusal)
        XCTAssertFalse(chat.isSending)
    }

    func testOldAnswersGoEvenWhenTheReloadFails() async {
        var online = true
        let chat = ChatViewModel(
            loadHistory: {
                guard online else { throw APIError.invalidResponse }
                return ChatResponse(messages: [self.message("2", "assistant", "Monday")])
            },
            ask: { _ in
                online = false
                throw self.sourceChanged()
            }
        )
        await chat.load()
        chat.input = "When?"
        await chat.send()

        XCTAssertTrue(chat.messages.isEmpty)
        XCTAssertEqual(chat.input, "When?")
        XCTAssertEqual(chat.error, refusal)
    }

    /// Holds each history request until the test answers it.
    @MainActor
    private final class SlowHistory {
        private var waiting: [CheckedContinuation<ChatResponse, Never>] = []
        func load() async -> ChatResponse {
            await withCheckedContinuation { waiting.append($0) }
        }
        func answer(_ index: Int, _ messages: [ChatMessage]) {
            guard waiting.indices.contains(index) else { return XCTFail("history was not read \(index + 1) times") }
            waiting[index].resume(returning: ChatResponse(messages: messages))
        }
        func waitForRequests(_ wanted: Int) async {
            for _ in 0..<1_000 where waiting.count < wanted { await Task.yield() }
        }
    }

    func testAnEarlierLoadCannotRestoreReplacedAnswers() async {
        let history = SlowHistory()
        let chat = ChatViewModel(loadHistory: { await history.load() }, ask: { _ in throw self.sourceChanged() })
        let first = Task { await chat.load() }
        await history.waitForRequests(1)
        chat.input = "When?"
        let sending = Task { await chat.send() }
        await history.waitForRequests(2)
        history.answer(1, [message("4", "assistant", "Ana")])
        await sending.value
        XCTAssertEqual(chat.messages.map(\.content), ["Ana"])

        // The load from before the question finally returns.
        history.answer(0, [message("2", "assistant", "Monday")])
        await first.value
        XCTAssertEqual(chat.messages.map(\.content), ["Ana"])
        XCTAssertEqual(chat.input, "When?")
    }

    func testAnEarlierLoadCannotRemoveANewAnswer() async {
        let history = SlowHistory()
        let answer = [message("3", "user", "When?"), message("4", "assistant", "Friday")]
        let chat = ChatViewModel(loadHistory: { await history.load() }, ask: { _ in ChatResponse(messages: answer) })
        let first = Task { await chat.load() }
        await history.waitForRequests(1)
        chat.input = "When?"
        let sending = Task { await chat.send() }
        await history.waitForRequests(2)
        history.answer(1, answer)
        await sending.value
        history.answer(0, [message("2", "assistant", "Monday")])
        await first.value
        XCTAssertEqual(chat.messages.map(\.content), ["When?", "Friday"])
        XCTAssertFalse(chat.isSending)
    }

    func testAnyOtherFailureKeepsTheConversation() async {
        let chat = ChatViewModel(
            loadHistory: { ChatResponse(messages: [self.message("2", "assistant", "Monday")]) },
            ask: { _ in throw APIError.httpError(statusCode: 500, code: "ai_error", message: "Try again") }
        )
        await chat.load()
        chat.input = "When?"
        await chat.send()

        XCTAssertEqual(chat.messages.map(\.content), ["Monday"])
        XCTAssertEqual(chat.input, "When?")
        XCTAssertNotNil(chat.error)
    }
}
