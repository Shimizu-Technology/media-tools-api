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

    private func waitUntil(_ what: String, line: UInt = #line, _ met: () -> Bool) async throws {
        for _ in 0..<100 where !met() { try await Task.sleep(for: .milliseconds(50)) }
        XCTAssertTrue(met(), what, line: line)
    }

    /// The freeze after the second long answer needs the real app. See
    /// `testTwoLongAnswersLeaveTheChatResponsive` in MediaToolsUITests.
    func testTheEndOfTheNewestLongAnswerIsInView() async throws {
        var saved: [ChatMessage] = []
        let model = ChatViewModel(
            loadHistory: { ChatResponse(messages: saved) },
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
        try await Task.sleep(for: .milliseconds(500))
        for question in ["First", "Second"] {
            model.input = question
            await model.send()
            try await Task.sleep(for: .milliseconds(800))
        }
        XCTAssertEqual(model.messages.count, 4)
        let scroll = try XCTUnwrap(conversation)
        XCTAssertGreaterThan(scroll.contentSize.height, scroll.bounds.height)
        // The end of the newest answer is in view. Its actions and the page
        // margin are all that may sit below the fold.
        try await waitUntil("The newest answer is in view") { distanceFromEnd(scroll) < 40 }
    }

    func testEveryFailedRefreshShowsAndSpeaksItsNote() async throws {
        let turn = [
            ChatMessage(id: "q", role: "user", content: "When?", citations: nil),
            ChatMessage(id: "a", role: "assistant", content: longAnswer("Long") + "\n" + longAnswer("Longer"), citations: nil),
        ]
        let model = ChatViewModel(
            loadHistory: { throw APIError.invalidResponse },
            ask: { _ in ChatResponse(messages: turn) }
        )
        try show(model)
        try await Task.sleep(for: .milliseconds(500))
        model.input = "When?"
        await model.send()
        try await waitUntil("The first note is spoken") { announcements == [RefreshFailedNote.message] }
        let scroll = try XCTUnwrap(conversation)
        try await waitUntil("The first note is in view") { distanceFromEnd(scroll) < 40 }

        // Reading the start of the answer when the next refresh fails.
        scroll.setContentOffset(CGPoint(x: 0, y: -scroll.adjustedContentInset.top), animated: false)
        try await Task.sleep(for: .milliseconds(200))
        XCTAssertGreaterThan(distanceFromEnd(scroll), 100)
        await model.load()
        try await waitUntil("The second note is spoken") { announcements.count == 2 }
        try await waitUntil("The second note is in view") { distanceFromEnd(scroll) < 40 }
    }
}
