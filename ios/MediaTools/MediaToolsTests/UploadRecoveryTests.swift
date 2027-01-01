import XCTest
@testable import MediaTools

/// Answers like the server without a network. Nothing here can start a real
/// transfer: every presign fails, which is enough to show that a send was tried.
@MainActor
private final class FakeUploadServer: RecordingUploadServicing {
    private(set) var presigns = 0
    private(set) var completions: [String] = []
    /// Taken in order. Once empty, a completion succeeds.
    var completionErrors: [Error] = []

    func getAudioItem(_ id: String, expectedOwnerID: String?) async throws -> AudioTranscription {
        throw URLError(.notConnectedToInternet)
    }
    func uploadAudio(fileURL: URL, filename: String, mimeType: String, contentType: String, expectedOwnerID: String?) async throws -> AudioTranscription {
        throw URLError(.notConnectedToInternet)
    }
    func presignAudioUpload(filename: String, mimeType: String, sizeBytes: Int64, expectedOwnerID: String?) async throws -> AudioUploadPresignResponse {
        presigns += 1
        throw APIError.invalidFile(message: "No transfer in tests")
    }
    func completeAudioUpload(_ completion: AudioUploadCompleteRequest, expectedOwnerID: String?) async throws -> AudioTranscription {
        completions.append(completion.objectKey)
        if !completionErrors.isEmpty { throw completionErrors.removeFirst() }
        let data = Data(#"{"id":"remote-1","title":"Memo","status":"pending"}"#.utf8)
        return try APIClient.makeDecoder().decode(AudioTranscription.self, from: data)
    }
    func importSharedLink(_ link: String, expectedOwnerID: String?) async throws {}
    func importSharedPDF(fileURL: URL, filename: String, expectedOwnerID: String?) async throws {}
}

@MainActor
private final class BackgroundTimeLog {
    private(set) var held: [String] = []

    final class Lease: BackgroundTimeHolding {
        private let onEnd: @MainActor () -> Void
        init(onEnd: @escaping @MainActor () -> Void) { self.onEnd = onEnd }
        func end() { onEnd() }
    }

    func begin(_ name: String) -> any BackgroundTimeHolding {
        held.append(name)
        return Lease { [weak self] in
            guard let self, let index = self.held.firstIndex(of: name) else { return }
            self.held.remove(at: index)
        }
    }
}

@MainActor
final class UploadRecoveryTests: XCTestCase {
    private static let objectKey = "audio/first-try.m4a"
    private var directory: URL!
    private var defaults: UserDefaults!
    private var suiteName: String!
    private var recorder: RecordingCoordinator!
    private var uploader: RecordingUploadCoordinator!
    private var server: FakeUploadServer!
    private var backgroundTime: BackgroundTimeLog!
    private var recordingID: UUID!

    /// Leaves one recording in the state it has while iOS is sending it.
    override func setUp() async throws {
        directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString, isDirectory: true)
        suiteName = "UploadRecoveryTests.\(UUID().uuidString)"
        defaults = try XCTUnwrap(UserDefaults(suiteName: suiteName))
        let store = try RecordingStore(rootDirectory: directory.appendingPathComponent("recordings"))
        var recording = store.makeRecording(contentType: "meeting", ownerID: "owner-a")
        recording.state = .uploading
        recording.uploadObjectKey = Self.objectKey
        recording.uploadSizeBytes = 42
        recording.uploadMimeType = "audio/mp4"
        try Data(repeating: 1, count: 42).write(to: store.fileURL(for: recording))
        try store.saveRecordings([recording])
        recordingID = recording.id

        let consent = AIProcessingConsentManager(defaults: defaults)
        consent.setActiveOwnerID("owner-a")
        consent.allow()
        recorder = RecordingCoordinator(store: store, localAccountDefaults: defaults)
        recorder.setActiveOwnerID("owner-a")
        server = FakeUploadServer()
        backgroundTime = BackgroundTimeLog()
        uploader = RecordingUploadCoordinator(
            recorder: recorder,
            service: server,
            watchStore: try TranscriptionWatchStore(rootDirectory: directory.appendingPathComponent("watches")),
            localAccountDefaults: defaults,
            aiProcessingConsent: consent,
            isForeground: { false },
            beginBackgroundTime: { [backgroundTime] in backgroundTime!.begin($0) }
        )
    }

    override func tearDown() async throws {
        BackgroundUploadService.shared.receiver = nil
        await uploader.setActiveOwnerID(nil)
        defaults.removePersistentDomain(forName: suiteName)
        try? FileManager.default.removeItem(at: directory)
    }

    private var state: LocalRecordingState? { recorder.recording(withID: recordingID)?.state }

    private func failTransfer(afterRetries attempt: Int? = nil) {
        uploader.receiveBackgroundUploadEvent(.failed(
            metadata: BackgroundUploadMetadata(
                recordingID: recordingID, ownerID: "owner-a", filename: "memo.m4a",
                objectKey: Self.objectKey, sizeBytes: 42, mimeType: "audio/mp4",
                contentType: "meeting", retryAttempt: attempt
            ),
            message: "Upload was rejected with HTTP 503.",
            shouldRetry: true
        ))
    }

    private func wait(upTo seconds: Double = 5, until condition: () -> Bool) async throws {
        let deadline = ContinuousClock.now + .seconds(seconds)
        while !condition(), ContinuousClock.now < deadline {
            try await Task.sleep(for: .milliseconds(20))
        }
    }

    // MARK: A failed background transfer

    func testAFailedTransferIsSentAgainBeforeIOSMaySuspendTheApp() async throws {
        let identifier = ShareDirectUpload.sessionIdentifier(for: UUID())
        var presignsWhenReleased: Int?
        BackgroundUploadService.shared.acceptBackgroundEvents(identifier: identifier) { [server] in
            MainActor.assumeIsolated { presignsWhenReleased = server!.presigns }
        }
        failTransfer()
        XCTAssertEqual(server.presigns, 0, "The first retry still waits two seconds")

        // iOS has now reported everything that happened while the app was away.
        let configuration = URLSessionConfiguration.background(withIdentifier: identifier)
        let session = URLSession(configuration: configuration)
        defer { session.invalidateAndCancel() }
        BackgroundUploadService.shared.urlSessionDidFinishEvents(forBackgroundURLSession: session)

        try await wait(upTo: 10) { presignsWhenReleased != nil }
        XCTAssertEqual(presignsWhenReleased, 1, "Releasing iOS first would leave the recording unsent")
    }

    func testAShortRetryHoldsBackgroundTimeUntilItHasStarted() async throws {
        failTransfer()

        XCTAssertEqual(backgroundTime.held, ["retry-\(recordingID.uuidString)"])
        try await wait { server.presigns == 1 && backgroundTime.held.isEmpty }
        XCTAssertEqual(server.presigns, 1)
        XCTAssertTrue(backgroundTime.held.isEmpty, "Background time is given back")
    }

    /// The count travels with the transfer, so a new launch continues the backoff.
    func testRepeatedFailuresKeepBackingOffAfterARelaunch() async throws {
        failTransfer(afterRetries: 5)

        let started = ContinuousClock.now
        await uploader.finishUrgentUploadWork()

        XCTAssertLessThan(ContinuousClock.now - started, .seconds(1), "A 60-second wait must not hold iOS")
        XCTAssertTrue(backgroundTime.held.isEmpty)
        try await Task.sleep(for: .seconds(2.5))
        XCTAssertEqual(server.presigns, 0, "Starting over at two seconds would send the file in a loop")
        XCTAssertEqual(state, .waitingForUpload)
    }

    func testTheRetryCountTravelsWithATransferAndOlderTransfersStillDecode() throws {
        let sent = BackgroundUploadMetadata(
            recordingID: recordingID, ownerID: "owner-a", filename: "memo.m4a",
            objectKey: Self.objectKey, sizeBytes: 42, mimeType: "audio/mp4",
            contentType: "meeting", retryAttempt: 3
        )
        let data = try JSONEncoder().encode(sent)
        XCTAssertEqual(try JSONDecoder().decode(BackgroundUploadMetadata.self, from: data).retryAttempt, 3)

        // A transfer that the previous app version started has no count.
        var fields = try XCTUnwrap(JSONSerialization.jsonObject(with: data) as? [String: Any])
        fields["retryAttempt"] = nil
        let older = try JSONSerialization.data(withJSONObject: fields)
        XCTAssertNil(try JSONDecoder().decode(BackgroundUploadMetadata.self, from: older).retryAttempt)
    }

    // MARK: A result nobody heard

    func testAnUploadThatFinishedUnheardIsCompletedNotSentAgain() async throws {
        uploader.resumePendingWork()
        try await wait { state == .serverProcessing }

        XCTAssertEqual(state, .serverProcessing)
        XCTAssertEqual(server.completions, [Self.objectKey])
        XCTAssertEqual(server.presigns, 0, "The whole file was already there")
    }

    func testAnUploadThatNeverArrivedIsSentAgain() async throws {
        server.completionErrors = [
            APIError.httpError(statusCode: 502, code: "storage_error", message: "Uploaded object could not be verified"),
        ]
        uploader.resumePendingWork()
        try await wait { server.presigns == 1 }

        XCTAssertEqual(server.presigns, 1)
        XCTAssertEqual(server.completions, [Self.objectKey])
    }

    func testNoAnswerAsksAgainInsteadOfSendingTheFile() async throws {
        server.completionErrors = [URLError(.notConnectedToInternet)]
        uploader.resumePendingWork()
        try await wait { server.completions.count == 1 }
        XCTAssertEqual(state, .uploading, "Ending the app here must ask again, not assume the file arrived")

        try await wait { state == .serverProcessing }
        XCTAssertEqual(server.completions, [Self.objectKey, Self.objectKey])
        XCTAssertEqual(server.presigns, 0)
    }
}
