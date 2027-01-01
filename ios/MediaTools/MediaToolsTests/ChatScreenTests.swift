import Observation
import SwiftUI
import XCTest
@testable import MediaTools

/// Runs the real chat screen in a window, because scrolling only exists once
/// SwiftUI lays the conversation out (#151).
@MainActor
final class ChatScreenTests: XCTestCase {
    private var window: UIWindow?
    private var announcements: [String] = []

    override func tearDown() async throws {
        window?.isHidden = true
        window = nil
    }

    private func show(_ model: ChatViewModel) throws {
        let scene = try XCTUnwrap(UIApplication.shared.connectedScenes.compactMap { $0 as? UIWindowScene }.first)
        let window = UIWindow(windowScene: scene)
        window.rootViewController = UIHostingController(
            rootView: ChatView(model: model, announce: { self.announcements.append($0) })
                .environment(AIProcessingConsentManager.shared)
        )
        window.makeKeyAndVisible()
        self.window = window
    }

    private func longAnswer(_ name: String) -> String {
        (1...14).map { "\(name) line \($0): the team agreed on this point." }.joined(separator: "\n")
    }

    /// The conversation, not the text field, which scrolls too.
    private var conversation: UIScrollView? {
        func find(_ view: UIView) -> UIScrollView? {
            if let scroll = view as? UIScrollView, !(view is UITextView) { return scroll }
            return view.subviews.lazy.compactMap(find).first
        }
        return window.flatMap(find)
    }

    private func distanceFromEnd(_ scroll: UIScrollView) -> CGFloat {
        scroll.contentSize.height + scroll.adjustedContentInset.bottom - scroll.bounds.maxY
    }

    /// Generous, because it only runs out when something is broken.
    private func waitUntil(_ what: String, line: UInt = #line, _ met: () -> Bool) async throws {
        for _ in 0..<600 where !met() { try await Task.sleep(for: .milliseconds(50)) }
        XCTAssertTrue(met(), what, line: line)
    }

    /// Waits until the conversation is longer than the screen, shows its end and
    /// has stopped moving. Near the end alone is not enough: that is also true
    /// before a long answer is laid out, and while the scroll to it is running.
    /// A scroll still running would undo the next one.
    ///
    /// Still means the same for 30 screen refreshes in a row. SwiftUI moves the
    /// scroll on those refreshes, so a busy computer slows both together, and
    /// 30 of them last far longer than `Theme.quick`.
    private func waitUntilRestingAtTheEnd(_ what: String, line: UInt = #line) async throws -> UIScrollView {
        let scroll = try XCTUnwrap(conversation, line: line)
        let refreshes = ScreenRefreshes()
        defer { refreshes.stop() }
        var last: [CGFloat] = []
        var still = 0
        for _ in 0..<1_800 where still < 30 {
            await refreshes.next()
            let now = [
                scroll.contentOffset.y, scroll.contentSize.height,
                scroll.bounds.height, scroll.adjustedContentInset.bottom,
            ]
            let atTheEnd = scroll.contentSize.height > scroll.bounds.height + 100 && distanceFromEnd(scroll) < 40
            still = atTheEnd && now == last ? still + 1 : 0
            last = now
        }
        XCTAssertEqual(still, 30, "\(what), \(distanceFromEnd(scroll)) from the end", line: line)
        return scroll
    }

    /// The screen refreshes that SwiftUI's animations run on.
    @MainActor
    private final class ScreenRefreshes: NSObject {
        private var link: CADisplayLink?
        private var waiting: CheckedContinuation<Void, Never>?

        override init() {
            super.init()
            link = CADisplayLink(target: self, selector: #selector(refreshed))
            link?.add(to: .main, forMode: .common)
        }

        func next() async { await withCheckedContinuation { waiting = $0 } }
        /// A display link keeps its target alive until it is stopped.
        func stop() { link?.invalidate() }

        @objc private func refreshed() {
            waiting?.resume()
            waiting = nil
        }
    }

    /// The freeze after the second long answer needs the real app. See
    /// `testTwoLongAnswersLeaveTheChatResponsive` in MediaToolsUITests.
    func testTheEndOfTheNewestLongAnswerIsInView() async throws {
        var saved: [ChatMessage] = []
        var loads = 0
        let model = ChatViewModel(
            loadHistory: {
                loads += 1
                return ChatResponse(messages: saved)
            },
            ask: { question in
                try await Task.sleep(for: .milliseconds(300))
                let turn = [
                    ChatMessage(id: "q\(saved.count)", role: "user", content: question, citations: nil),
                    ChatMessage(id: "a\(saved.count)", role: "assistant", content: self.longAnswer(question), citations: nil),
                ]
                saved += turn
                return ChatResponse(messages: turn)
            }
        )
        try show(model)
        try await waitUntil("The history is read") { loads == 1 }
        for question in ["First", "Second"] {
            model.input = question
            await model.send()
        }
        XCTAssertEqual(model.messages.count, 4)
        // The end of the newest answer is in view. Its actions and the page
        // margin are all that may sit below the fold.
        _ = try await waitUntilRestingAtTheEnd("The newest answer is in view")
    }

    /// Shows a long answer whose refresh failed, with the note at the end in view.
    private func showAFailedRefresh() async throws -> (model: ChatViewModel, scroll: UIScrollView) {
        let turn = [
            ChatMessage(id: "q", role: "user", content: "When?", citations: nil),
            ChatMessage(id: "a", role: "assistant", content: longAnswer("Long") + "\n" + longAnswer("Longer"), citations: nil),
        ]
        var loads = 0
        let model = ChatViewModel(
            loadHistory: {
                loads += 1
                throw APIError.invalidResponse
            },
            ask: { _ in ChatResponse(messages: turn) }
        )
        try show(model)
        // Later, the first load would count as one more failed refresh.
        try await waitUntil("The history is read") { loads == 1 }
        model.input = "When?"
        await model.send()
        try await waitUntil("The first note is spoken") { !announcements.isEmpty }
        return (model, try await waitUntilRestingAtTheEnd("The first note is in view"))
    }

    func testEveryFailedRefreshShowsAndSpeaksItsNote() async throws {
        let (model, scroll) = try await showAFailedRefresh()
        XCTAssertEqual(announcements, [RefreshFailedNote.message])

        // Reading the start of the answer when the next refresh fails.
        scroll.setContentOffset(CGPoint(x: 0, y: -scroll.adjustedContentInset.top), animated: false)
        XCTAssertGreaterThan(distanceFromEnd(scroll), 100)
        await model.load()
        try await waitUntil("The second note is spoken") { announcements.count > 1 }
        _ = try await waitUntilRestingAtTheEnd("The second note is in view")
        XCTAssertEqual(announcements, [RefreshFailedNote.message, RefreshFailedNote.message])
    }

    /// Takes space from the chat as the keyboard does. A simulator shows a real
    /// one or not, depending on its settings, and at no fixed moment (#198).
    /// This is taller, so it takes space even above a real one.
    private func raiseAKeyboard(over scroll: UIScrollView, line: UInt = #line) async throws {
        let before = scroll.bounds.height
        window?.rootViewController?.additionalSafeAreaInsets.bottom = 400
        try await waitUntil("The keyboard takes space", line: line) { scroll.bounds.height < before - 50 }
    }

    func testAKeyboardThatComesUpLateDoesNotCoverTheNote() async throws {
        let (_, scroll) = try await showAFailedRefresh()
        try await raiseAKeyboard(over: scroll)
        _ = try await waitUntilRestingAtTheEnd("The note is still in view")
    }

    private func waitForScreenRefreshes(_ count: Int) async {
        let refreshes = ScreenRefreshes()
        defer { refreshes.stop() }
        for _ in 0..<count { await refreshes.next() }
    }

    /// SwiftUI learns from these calls that a finger moves the conversation. It
    /// needs a few screen refreshes to see each one.
    private func putAFingerDown(on scroll: UIScrollView) async throws {
        try XCTUnwrap(scroll.delegate).scrollViewWillBeginDragging?(scroll)
        await waitForScreenRefreshes(5)
    }

    private func liftTheFinger(from scroll: UIScrollView) async {
        scroll.delegate?.scrollViewDidEndDragging?(scroll, willDecelerate: false)
        await waitForScreenRefreshes(5)
    }

    private func assertAKeyboardDoesNotScroll(_ scroll: UIScrollView, line: UInt = #line) async throws {
        let before = scroll.contentOffset.y
        try await raiseAKeyboard(over: scroll, line: line)
        // As long as the other tests need to see the chat at rest.
        await waitForScreenRefreshes(30)
        XCTAssertEqual(scroll.contentOffset.y, before, accuracy: 1, line: line)
    }

    func testAKeyboardDoesNotMoveAReaderWhoScrolledAway() async throws {
        let (_, scroll) = try await showAFailedRefresh()
        try await putAFingerDown(on: scroll)
        scroll.setContentOffset(CGPoint(x: 0, y: -scroll.adjustedContentInset.top), animated: false)
        await liftTheFinger(from: scroll)
        XCTAssertGreaterThan(distanceFromEnd(scroll), 100)
        try await assertAKeyboardDoesNotScroll(scroll)
    }

    /// Where a drag ends is the reader's choice, even if the chat scrolled by
    /// itself meanwhile. Twice, because SwiftUI stops reporting the drag after
    /// the first time. Without a real finger the conversation stays where that
    /// scroll put it, so this checks that the keyboard does not add another.
    func testScrollsDuringADragDoNotHoldTheReaderAtTheEnd() async throws {
        let (model, scroll) = try await showAFailedRefresh()
        try await putAFingerDown(on: scroll)
        for spoken in 2...3 {
            await model.load()
            try await waitUntil("Note \(spoken) is spoken") { announcements.count == spoken }
            _ = try await waitUntilRestingAtTheEnd("Note \(spoken) is in view")
        }
        await liftTheFinger(from: scroll)
        try await assertAKeyboardDoesNotScroll(scroll)
    }

    /// Every answer is laid out at once, so drawing them all again for each
    /// letter would make typing slow in a long conversation.
    func testTypingDoesNotDrawTheConversationAgain() {
        func redraws(after change: (ChatViewModel) -> Void) -> Bool {
            let model = ChatViewModel(
                loadHistory: { throw APIError.invalidResponse },
                ask: { _ in ChatResponse(messages: []) }
            )
            let drawnAgain = expectation(description: "The chat screen is drawn again")
            drawnAgain.assertForOverFulfill = false
            withObservationTracking {
                _ = ChatView(model: model).body
            } onChange: {
                drawnAgain.fulfill()
            }
            change(model)
            return XCTWaiter().wait(for: [drawnAgain], timeout: 0) == .completed
        }
        XCTAssertFalse(redraws { $0.input = "W" })
        // The same check does notice what the screen itself shows.
        XCTAssertTrue(redraws { $0.error = "Offline" })
    }
}
