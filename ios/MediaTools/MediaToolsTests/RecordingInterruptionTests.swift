import AVFoundation
import XCTest
@testable import MediaTools

private final class QuietRecordingActivities: RecordingActivityManaging {
    let areActivitiesEnabled = true
    func start(for recording: LocalRecording) async throws {}
    func update(recordingID: UUID, isPaused: Bool, isInterrupted: Bool, duration: TimeInterval) async {}
    func end(recordingID: UUID?, finalDuration: TimeInterval) async {}
}

/// A phone call during a meeting must leave one recording that can carry on, whatever
/// iOS reports when the call ends.
@MainActor
final class RecordingInterruptionTests: XCTestCase {
    private var directory: URL!
    private var defaults: UserDefaults!
    private var suiteName: String!
    private var recorder: RecordingCoordinator!

    override func setUp() async throws {
        directory = FileManager.default.temporaryDirectory
            .appendingPathComponent(UUID().uuidString, isDirectory: true)
        suiteName = "RecordingInterruptionTests.\(UUID().uuidString)"
        defaults = try XCTUnwrap(UserDefaults(suiteName: suiteName))
        recorder = RecordingCoordinator(
            store: try RecordingStore(rootDirectory: directory.appendingPathComponent("recordings")),
            simulatesCapture: true,
            activityManager: QuietRecordingActivities(),
            localAccountDefaults: defaults,
            availableCapacity: { _ in 10 * 1_024 * 1_024 * 1_024 }
        )
        recorder.start(contentType: "meeting")
        XCTAssertEqual(recorder.captureState, .recording)
    }

    override func tearDown() async throws {
        if recorder.isRecording { recorder.stop() }
        recorder = nil
        defaults.removePersistentDomain(forName: suiteName)
        try? FileManager.default.removeItem(at: directory)
    }

    private func post(_ type: AVAudioSession.InterruptionType, shouldResume: Bool = false) {
        var userInfo: [AnyHashable: Any] = [AVAudioSessionInterruptionTypeKey: type.rawValue]
        if type == .ended {
            let options: AVAudioSession.InterruptionOptions = shouldResume ? .shouldResume : []
            userInfo[AVAudioSessionInterruptionOptionKey] = options.rawValue
        }
        NotificationCenter.default.post(
            name: AVAudioSession.interruptionNotification,
            object: AVAudioSession.sharedInstance(),
            userInfo: userInfo
        )
    }

    /// The observer hops to the main actor, so the change lands a moment later.
    private func waitFor(_ state: RecordingCaptureState, file: StaticString = #filePath, line: UInt = #line) async {
        for _ in 0..<200 where recorder.captureState != state {
            try? await Task.sleep(for: .milliseconds(5))
        }
        XCTAssertEqual(recorder.captureState, state, file: file, line: line)
    }

    private func waitForMessage(_ message: String, file: StaticString = #filePath, line: UInt = #line) async {
        for _ in 0..<200 where recorder.statusMessage != message {
            try? await Task.sleep(for: .milliseconds(5))
        }
        XCTAssertEqual(recorder.statusMessage, message, file: file, line: line)
    }

    /// Gives a notification that should change nothing every chance to.
    private func settle() async {
        for _ in 0..<20 { try? await Task.sleep(for: .milliseconds(5)) }
    }

    private var savedRecordings: [LocalRecording] { recorder.pendingRecordings }

    /// The reported defect: an answered call ended without iOS offering the microphone
    /// back, and the recording was finalized, so the rest of the meeting needed a new one.
    /// It stays interrupted, not paused: iOS gave the microphone away, so the Live Activity
    /// sends Resume to the app rather than trying it from the background.
    func testACallThatEndsWithoutResumeLeavesTheSameRecordingWaitingToContinue() async {
        let recordingID = savedRecordings.first?.id
        post(.began)
        await waitFor(.interrupted)
        post(.ended, shouldResume: false)
        await waitForMessage(RecordingCoordinator.heldAfterInterruptionMessage)

        XCTAssertEqual(recorder.captureState, .interrupted)
        XCTAssertTrue(recorder.isRecording, "Capture is still open, not saved and closed")
        XCTAssertEqual(savedRecordings.count, 1)
        XCTAssertEqual(savedRecordings.first?.state, .recording)

        XCTAssertTrue(recorder.resume())
        XCTAssertEqual(recorder.captureState, .recording)
        recorder.stop()
        XCTAssertEqual(savedRecordings.map(\.id), [recordingID].compactMap { $0 })
        XCTAssertEqual(savedRecordings.first?.state, .ready)
    }

    /// iOS does not promise an end to every interruption, so Resume cannot wait for one.
    func testResumeWorksWhenIOSNeverReportsTheEnd() async {
        post(.began)
        await waitFor(.interrupted)

        XCTAssertTrue(recorder.resume())
        XCTAssertEqual(recorder.captureState, .recording)

        // An end that arrives after the person resumed must not pause them again.
        post(.ended, shouldResume: false)
        await settle()
        XCTAssertEqual(recorder.captureState, .recording)
    }

    func testACallThatOffersTheMicrophoneBackContinuesOnItsOwn() async {
        post(.began)
        await waitFor(.interrupted)
        post(.ended, shouldResume: true)
        await waitFor(.recording)
        XCTAssertEqual(recorder.statusMessage, "Recording resumed")
        XCTAssertEqual(savedRecordings.count, 1)
    }

    /// Someone who paused before the call meant to, and the end of the call keeps it so.
    func testARecordingPausedBeforeTheCallStaysPausedAfterIt() async {
        XCTAssertTrue(recorder.pause())
        post(.began)
        await waitFor(.interrupted)
        post(.ended, shouldResume: true)
        await waitFor(.paused)
        XCTAssertEqual(recorder.statusMessage, "Recording paused")
    }

    /// An interruption type from a later iOS must not close the recording either.
    /// A second call while the first one's recording waits says a call is on again.
    func testASecondCallWhileWaitingSaysSo() async {
        post(.began)
        await waitFor(.interrupted)
        post(.ended, shouldResume: false)
        await waitForMessage(RecordingCoordinator.heldAfterInterruptionMessage)
        post(.began)
        await waitForMessage(RecordingCoordinator.interruptedMessage)
        XCTAssertEqual(recorder.captureState, .interrupted)

        // That second call ending must not start recording again without a tap.
        post(.ended, shouldResume: true)
        await waitForMessage(RecordingCoordinator.heldAfterInterruptionMessage)
        XCTAssertEqual(recorder.captureState, .interrupted)
    }

    /// An earlier recording's upload finishing replaces the status line, but the one
    /// waiting after the call is still paused, not interrupted again.
    func testAnUploadFinishingElsewhereLeavesTheRecordingWaiting() async {
        post(.began)
        await waitFor(.interrupted)
        post(.ended, shouldResume: false)
        await waitForMessage(RecordingCoordinator.heldAfterInterruptionMessage)
        XCTAssertTrue(recorder.isHeldAfterInterruption)

        recorder.markServerAccepted(UUID(), transcriptionID: "earlier-recording")
        XCTAssertNotEqual(recorder.statusMessage, RecordingCoordinator.heldAfterInterruptionMessage)
        XCTAssertTrue(recorder.isHeldAfterInterruption)

        post(.began)
        await waitForMessage(RecordingCoordinator.interruptedMessage)
        XCTAssertFalse(recorder.isHeldAfterInterruption, "A new call is on")
        post(.ended, shouldResume: false)
        await waitForMessage(RecordingCoordinator.heldAfterInterruptionMessage)
        XCTAssertTrue(recorder.isHeldAfterInterruption)

        XCTAssertTrue(recorder.resume())
        XCTAssertFalse(recorder.isHeldAfterInterruption)
    }

    func testAnUnknownInterruptionHoldsTheRecordingInsteadOfEndingIt() async {
        NotificationCenter.default.post(
            name: AVAudioSession.interruptionNotification,
            object: AVAudioSession.sharedInstance(),
            userInfo: [AVAudioSessionInterruptionTypeKey: UInt(99)]
        )
        await settle()
        XCTAssertTrue(recorder.isRecording)
        XCTAssertEqual(savedRecordings.first?.state, .recording)
    }
}
