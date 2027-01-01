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
        XCTAssertTrue(chat.refreshFailed)
        XCTAssertEqual(chat.input, "When?")
        XCTAssertEqual(chat.error, refusal)
    }

    /// Holds each history request until the test answers it.
    @MainActor
    private final class SlowHistory {
        private var waiting: [CheckedContinuation<ChatResponse?, Never>] = []
        func load() async -> ChatResponse {
            await withCheckedContinuation { waiting.append($0) } ?? ChatResponse(messages: [])
        }
        func loadOrFail() async throws -> ChatResponse {
            guard let response = await withCheckedContinuation({ waiting.append($0) }) else { throw APIError.invalidResponse }
            return response
        }
        func fail(_ index: Int) {
            guard waiting.indices.contains(index) else { return XCTFail("history was not read \(index + 1) times") }
            waiting[index].resume(returning: nil)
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

    func testRunningOutOfCreditsShowsThePlainMessageAndKeepsTheQuestion() async {
        let message = "Media Tools has run out of AI credits, so it can't answer questions right now."
        let chat = ChatViewModel(
            loadHistory: { ChatResponse(messages: [self.message("2", "assistant", "Monday")]) },
            ask: { _ in throw APIError.httpError(statusCode: 503, code: "provider_out_of_credits", message: message) }
        )
        await chat.load()
        chat.input = "When?"
        await chat.send()

        XCTAssertEqual(chat.error, message)
        XCTAssertEqual(chat.input, "When?")
        XCTAssertEqual(chat.messages.map(\.content), ["Monday"])
        XCTAssertFalse(chat.isSending)
    }

    // MARK: - A failed load after an answer

    func testUncheckedAnswersGoWhenTheReloadAfterAnAnswerFails() async {
        var loads = 0
        let chat = ChatViewModel(
            loadHistory: {
                loads += 1
                guard loads != 2 else { throw APIError.invalidResponse }
                return loads == 1
                    ? ChatResponse(messages: [self.message("2", "assistant", "Monday")])
                    : ChatResponse(
                        messages: [self.message("3", "user", "When?"), self.message("4", "assistant", "Friday")],
                        supersededMessages: [self.message("2", "assistant", "Monday")]
                    )
            },
            ask: { _ in
                ChatResponse(messages: [self.message("3", "user", "When?"), self.message("4", "assistant", "Friday")])
            }
        )
        await chat.load()
        XCTAssertEqual(chat.messages.map(\.content), ["Monday"])
        chat.input = "When?"
        await chat.send()

        XCTAssertEqual(chat.messages.map(\.content), ["When?", "Friday"])
        XCTAssertTrue(chat.refreshFailed)
        XCTAssertNil(chat.error)

        // Trying again brings back whatever the server still counts as current.
        await chat.load()
        XCTAssertEqual(chat.messages.map(\.content), ["When?", "Friday"])
        XCTAssertFalse(chat.refreshFailed)
        XCTAssertTrue(chat.hasSupersededMessages)
    }

    func testAFailedRetryKeepsOnlyTheNewTurn() async {
        var online = true
        let chat = ChatViewModel(
            loadHistory: {
                guard online else { throw APIError.invalidResponse }
                return ChatResponse(messages: [self.message("2", "assistant", "Monday")])
            },
            ask: { _ in
                online = false
                return ChatResponse(messages: [self.message("4", "assistant", "Friday")])
            }
        )
        await chat.load()
        chat.input = "When?"
        await chat.send()
        await chat.load()
        XCTAssertEqual(chat.messages.map(\.content), ["Friday"])
        XCTAssertTrue(chat.refreshFailed)
    }

    func testAGoodReloadMakesTheWholeConversationSafeToKeep() async {
        var online = true
        let all = [message("1", "user", "Who?"), message("2", "assistant", "Ana"), message("3", "user", "When?"), message("4", "assistant", "Friday")]
        let chat = ChatViewModel(
            loadHistory: {
                guard online else { throw APIError.invalidResponse }
                return ChatResponse(messages: all)
            },
            ask: { _ in ChatResponse(messages: Array(all.suffix(2))) }
        )
        chat.input = "When?"
        await chat.send()
        online = false
        await chat.load()
        XCTAssertEqual(chat.messages.map(\.content), ["Who?", "Ana", "When?", "Friday"])
        XCTAssertFalse(chat.refreshFailed)
    }

    func testAnEarlierFailureLeavesTheDecisionToTheNewerLoad() async {
        let history = SlowHistory()
        let monday = message("2", "assistant", "Monday")
        let answer = [message("3", "user", "Who?"), message("4", "assistant", "Ana")]
        let chat = ChatViewModel(loadHistory: { try await history.loadOrFail() }, ask: { _ in ChatResponse(messages: answer) })
        let first = Task { await chat.load() }
        await history.waitForRequests(1)
        history.answer(0, [monday])
        await first.value
        chat.input = "Who?"
        let sending = Task { await chat.send() }
        await history.waitForRequests(2)
        let newer = Task { await chat.load() }
        await history.waitForRequests(3)

        history.fail(1)
        await sending.value
        XCTAssertEqual(chat.messages.map(\.content), ["Monday", "Who?", "Ana"])
        XCTAssertFalse(chat.refreshFailed)

        history.fail(2)
        await newer.value
        XCTAssertEqual(chat.messages.map(\.content), ["Who?", "Ana"])
        XCTAssertTrue(chat.refreshFailed)
    }

    func testAFailedFirstLoadSaysNothing() async {
        let chat = ChatViewModel(loadHistory: { throw APIError.invalidResponse }, ask: { _ in ChatResponse(messages: []) })
        await chat.load()
        XCTAssertTrue(chat.messages.isEmpty)
        XCTAssertFalse(chat.refreshFailed)
    }

    // MARK: - Answers the server set aside

    func testSetAsideAnswersAreAnnouncedButNotShown() async throws {
        let body = #"{"messages":[],"superseded_messages":[{"id":"2","role":"assistant","content":"Monday","citations":[],"source_untracked":true}]}"#
        let response = try APIClient.makeDecoder().decode(ChatResponse.self, from: Data(body.utf8))
        let chat = ChatViewModel(loadHistory: { response }, ask: { _ in response })
        await chat.load()
        XCTAssertTrue(chat.hasSupersededMessages)
        XCTAssertTrue(chat.messages.isEmpty)
    }

    /// A replaced recording keeps its conversation (#194). Recorded turns carry
    /// no `source_untracked`, and only the turn asked since is shown.
    func testAReplacedRecordingShowsOnlyTheAnswersAskedSince() async throws {
        let body = #"""
        {"messages":[{"id":"3","role":"user","content":"When?","citations":[]},{"id":"4","role":"assistant","content":"Friday","citations":[]}],
         "superseded_messages":[{"id":"1","role":"user","content":"When?","citations":[]},{"id":"2","role":"assistant","content":"Monday","citations":[]}]}
        """#
        let response = try APIClient.makeDecoder().decode(ChatResponse.self, from: Data(body.utf8))
        let chat = ChatViewModel(loadHistory: { response }, ask: { _ in response })
        await chat.load()
        XCTAssertEqual(chat.messages.map(\.content), ["When?", "Friday"])
        XCTAssertTrue(chat.hasSupersededMessages)
    }

    func testNothingIsAnnouncedWhenEveryAnswerIsCurrent() async throws {
        for body in [#"{"messages":[]}"#, #"{"messages":[],"superseded_messages":[]}"#] {
            let response = try APIClient.makeDecoder().decode(ChatResponse.self, from: Data(body.utf8))
            let chat = ChatViewModel(loadHistory: { response }, ask: { _ in response })
            await chat.load()
            XCTAssertFalse(chat.hasSupersededMessages, body)
        }
    }

    // MARK: - A load that lands while a question is being answered

    private func chatMidSend(_ loaded: ChatResponse?, question: String = "When?") async -> (during: [String], after: [String]) {
        let history = SlowHistory()
        let answering = SlowHistory()
        let turn = [message("3", "user", question), message("4", "assistant", "Friday")]
        let chat = ChatViewModel(loadHistory: { try await history.loadOrFail() }, ask: { _ in await answering.load() })
        let first = Task { await chat.load() }
        await history.waitForRequests(1)
        chat.input = question
        let sending = Task { await chat.send() }
        await answering.waitForRequests(1)
        if let loaded { history.answer(0, loaded.messages) } else { history.fail(0) }
        await first.value
        let during = chat.messages.map(\.content)
        answering.answer(0, turn)
        // Before the next load, so nothing but the swap itself is tested.
        await history.waitForRequests(2)
        let after = chat.messages.map(\.content)
        history.answer(1, turn)
        await sending.value
        return (during, after)
    }

    func testALoadDuringASendKeepsTheQuestion() async {
        let shown = await chatMidSend(ChatResponse(messages: [message("1", "user", "Who?"), message("2", "assistant", "Ana")]))
        XCTAssertEqual(shown.during, ["Who?", "Ana", "When?"])
        XCTAssertEqual(shown.after, ["Who?", "Ana", "When?", "Friday"])
    }

    /// The last saved question may be an old one with the same words. Until the
    /// history has loaded once, its answer must not look like the reply.
    func testTheSameWordsInAHistoryThatArrivesLateAreNotTheReply() async {
        let shown = await chatMidSend(ChatResponse(messages: [message("1", "user", "When?"), message("2", "assistant", "Monday")]))
        XCTAssertEqual(shown.during, ["When?", "Monday", "When?"])
        XCTAssertEqual(shown.after, ["When?", "Monday", "When?", "Friday"])
    }

    func testLoadsThatAlreadyHaveTheTurnDoNotRepeatIt() async {
        let history = SlowHistory()
        let answering = SlowHistory()
        let earlier = [message("1", "user", "When?"), message("2", "assistant", "Monday")]
        let turn = [message("3", "user", "When?"), message("4", "assistant", "Friday")]
        let chat = ChatViewModel(loadHistory: { await history.load() }, ask: { _ in await answering.load() })
        let first = Task { await chat.load() }
        await history.waitForRequests(1)
        history.answer(0, earlier)
        await first.value
        chat.input = "When?"
        let sending = Task { await chat.send() }
        await answering.waitForRequests(1)
        // The second load finds the saved turn on screen, and it is still the same turn.
        for request in 1...2 {
            let load = Task { await chat.load() }
            await history.waitForRequests(request + 1)
            history.answer(request, earlier + turn)
            await load.value
            XCTAssertEqual(chat.messages.map(\.content), ["When?", "Monday", "When?", "Friday"])
        }
        answering.answer(0, turn)
        await history.waitForRequests(4)
        history.answer(3, earlier + turn)
        await sending.value
        XCTAssertEqual(chat.messages.map(\.content), ["When?", "Monday", "When?", "Friday"])
    }

    /// After a failed refresh the history is off screen, so it can no longer tell.
    func testTheSameWordsAfterAFailedRefreshAreNotTheReply() async {
        let history = SlowHistory()
        let answering = SlowHistory()
        let monday = [message("1", "user", "When?"), message("2", "assistant", "Monday")]
        var refuses = true
        let chat = ChatViewModel(
            loadHistory: { try await history.loadOrFail() },
            ask: { _ in
                if refuses { throw self.sourceChanged() }
                return await answering.load()
            }
        )
        let first = Task { await chat.load() }
        await history.waitForRequests(1)
        history.answer(0, monday)
        await first.value
        chat.input = "When?"
        let refused = Task { await chat.send() }
        await history.waitForRequests(2)
        history.fail(1)
        await refused.value
        XCTAssertTrue(chat.refreshFailed)

        refuses = false
        let sending = Task { await chat.send() }
        await answering.waitForRequests(1)
        let retry = Task { await chat.load() }
        await history.waitForRequests(3)
        history.answer(2, monday)
        await retry.value
        XCTAssertEqual(chat.messages.map(\.content), ["When?", "Monday", "When?"])
        answering.answer(0, [message("3", "user", "When?"), message("4", "assistant", "Friday")])
        await history.waitForRequests(4)
        history.fail(3)
        await sending.value
    }

    /// The same, when the answer arrived and only the refresh after it failed.
    func testTheSameWordsAfterAnAnswerWhoseRefreshFailedAreNotTheReply() async {
        let history = SlowHistory()
        let answering = SlowHistory()
        let monday = [message("1", "user", "When?"), message("2", "assistant", "Monday")]
        let ana = [message("3", "user", "Who?"), message("4", "assistant", "Ana")]
        let chat = ChatViewModel(loadHistory: { try await history.loadOrFail() }, ask: { _ in await answering.load() })
        let first = Task { await chat.load() }
        await history.waitForRequests(1)
        history.answer(0, monday)
        await first.value

        chat.input = "Who?"
        let answered = Task { await chat.send() }
        await answering.waitForRequests(1)
        answering.answer(0, ana)
        await history.waitForRequests(2)
        history.fail(1)
        await answered.value
        XCTAssertTrue(chat.refreshFailed)
        XCTAssertEqual(chat.messages.map(\.content), ["Who?", "Ana"])

        chat.input = "When?"
        let sending = Task { await chat.send() }
        await answering.waitForRequests(2)
        let retry = Task { await chat.load() }
        await history.waitForRequests(3)
        history.answer(2, monday)
        await retry.value
        XCTAssertEqual(chat.messages.map(\.content), ["When?", "Monday", "When?"])
        answering.answer(1, [message("5", "user", "When?"), message("6", "assistant", "Friday")])
        await history.waitForRequests(4)
        history.fail(3)
        await sending.value
    }

    // MARK: - One question at a time

    func testASecondSendWaitsUntilTheHistoryIsReadAgain() async {
        let history = SlowHistory()
        var asked: [String] = []
        let turn = [message("3", "user", "When?"), message("4", "assistant", "Friday")]
        let chat = ChatViewModel(
            loadHistory: { await history.load() },
            ask: { question in
                asked.append(question)
                return ChatResponse(messages: turn)
            }
        )
        chat.input = "When?"
        let first = Task { await chat.send() }
        await history.waitForRequests(1)
        XCTAssertEqual(chat.messages.map(\.content), ["When?", "Friday"])
        XCTAssertTrue(chat.isSending)
        XCTAssertTrue(chat.isCheckingEarlierAnswers)

        chat.input = "Who?"
        let second = Task { await chat.send() }
        for _ in 0..<100 { await Task.yield() }
        XCTAssertEqual(asked, ["When?"])
        XCTAssertEqual(chat.input, "Who?")
        // A second send that did start would wait here for good.
        if asked.count > 1 { history.answer(1, turn) }

        history.answer(0, turn)
        await first.value
        await second.value
        XCTAssertFalse(chat.isSending)
        XCTAssertEqual(asked, ["When?"])
    }

    func testAskingTheSameQuestionAgainStillShowsIt() async {
        let earlier = [message("1", "user", "When?"), message("2", "assistant", "Monday")]
        let history = SlowHistory()
        let answering = SlowHistory()
        let chat = ChatViewModel(loadHistory: { await history.load() }, ask: { _ in await answering.load() })
        let first = Task { await chat.load() }
        await history.waitForRequests(1)
        history.answer(0, earlier)
        await first.value
        chat.input = "When?"
        let sending = Task { await chat.send() }
        await answering.waitForRequests(1)
        let second = Task { await chat.load() }
        await history.waitForRequests(2)
        history.answer(1, earlier)
        await second.value
        XCTAssertEqual(chat.messages.map(\.content), ["When?", "Monday", "When?"])

        answering.answer(0, [message("3", "user", "When?"), message("4", "assistant", "Friday")])
        await history.waitForRequests(3)
        history.answer(2, earlier)
        await sending.value
    }

    func testAFailedLoadDuringASendKeepsTheQuestion() async {
        let history = SlowHistory()
        let answering = SlowHistory()
        let chat = ChatViewModel(loadHistory: { try await history.loadOrFail() }, ask: { _ in await answering.load() })
        chat.input = "Who?"
        let first = Task { await chat.send() }
        await answering.waitForRequests(1)
        answering.answer(0, [message("2", "assistant", "Ana")])
        await history.waitForRequests(1)
        history.fail(0)
        await first.value

        chat.input = "When?"
        let second = Task { await chat.send() }
        await answering.waitForRequests(2)
        let retry = Task { await chat.load() }
        await history.waitForRequests(2)
        history.fail(1)
        await retry.value
        XCTAssertEqual(chat.messages.map(\.content), ["Ana", "When?"])

        answering.answer(1, [message("4", "assistant", "Friday")])
        await history.waitForRequests(3)
        history.fail(2)
        await second.value
        XCTAssertEqual(chat.messages.map(\.content), ["Friday"])
    }
}
