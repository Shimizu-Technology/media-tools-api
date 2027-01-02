import XCTest
@testable import MediaTools

/// Only the retry tests below expect one.
extension RecordingUploadServicing {
    func retryAudioItem(_ id: String, expectedOwnerID: String?) async throws -> AudioTranscription {
        throw URLError(.notConnectedToInternet)
    }
}

/// Answers like the server without a network. Presigning fails unless a test allows it.
@MainActor
private final class FakeUploadServer: RecordingUploadServicing {
    private(set) var presigns = 0
    private(set) var completions: [String] = []
    /// Taken in order. Once empty, a completion succeeds.
    var completionErrors: [Error] = []
    /// Taken in order. Once empty, presigning succeeds.
    var presignErrors: [Error] = Array(repeating: APIError.invalidFile(message: "No transfer in tests"), count: 50)
    /// Runs while a completion is on its way, before its answer.
    var duringCompletion: (() async -> Void)?

    /// What the server says about the item: its status, or an error. Offline when empty.
    /// The last answer repeats.
    var itemAnswers: [Result<String, Error>] = []
    var retryError: Error?
    private(set) var retriedItems: [String] = []

    private func item(_ status: String) throws -> AudioTranscription {
        let data = Data(#"{"id":"remote-1","title":"Memo","status":"\#(status)"}"#.utf8)
        return try APIClient.makeDecoder().decode(AudioTranscription.self, from: data)
    }
    func getAudioItem(_ id: String, expectedOwnerID: String?) async throws -> AudioTranscription {
        guard let answer = itemAnswers.first else { throw URLError(.notConnectedToInternet) }
        if itemAnswers.count > 1 { itemAnswers.removeFirst() }
        return try item(answer.get())
    }
    func retryAudioItem(_ id: String, expectedOwnerID: String?) async throws -> AudioTranscription {
        retriedItems.append(id)
        if let retryError { throw retryError }
        return try item("pending")
    }
    func uploadAudio(fileURL: URL, filename: String, mimeType: String, contentType: String, expectedOwnerID: String?) async throws -> AudioTranscription {
        throw URLError(.notConnectedToInternet)
    }
    func presignAudioUpload(filename: String, mimeType: String, sizeBytes: Int64, expectedOwnerID: String?) async throws -> AudioUploadPresignResponse {
        presigns += 1
        if !presignErrors.isEmpty { throw presignErrors.removeFirst() }
        return AudioUploadPresignResponse(
            uploadUrl: URL(string: "https://storage.invalid/\(presigns)")!, objectKey: "audio/\(presigns).m4a",
            storedName: "\(presigns).m4a", uploadId: "u", expiresIn: "360m"
        )
    }
    func completeAudioUpload(_ completion: AudioUploadCompleteRequest, expectedOwnerID: String?) async throws -> AudioTranscription {
        completions.append(completion.objectKey)
        await duringCompletion?()
        duringCompletion = nil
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
    /// What would have been handed to iOS. No test starts a real transfer.
    private var transfers: [BackgroundUploadMetadata] = []
    private var waits: [TimeInterval] = []
    private var skipsWaits = false
    /// Answers each lookup of running transfers, in order. Once empty, none are running.
    private var lookups: [() -> Set<UUID>] = []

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
            beginBackgroundTime: { [backgroundTime] in backgroundTime!.begin($0) },
            waitBeforeRetry: { [weak self] seconds in
                self?.waits.append(seconds)
                try? await Task.sleep(for: self?.skipsWaits == true ? .milliseconds(10) : .seconds(seconds))
            },
            startTransfer: { [weak self] _, _, metadata, beforeResume in
                beforeResume(1)
                self?.transfers.append(metadata)
            },
            activeTransferIDs: { [weak self] in
                guard let self, !self.lookups.isEmpty else { return [] }
                return self.lookups.removeFirst()()
            }
        )
    }

    override func tearDown() async throws {
        BackgroundUploadService.shared.receiver = nil
        await uploader.setActiveOwnerID(nil)
        defaults.removePersistentDomain(forName: suiteName)
        try? FileManager.default.removeItem(at: directory)
    }

    private var state: LocalRecordingState? { recorder.recording(withID: recordingID)?.state }
    private var row: String { recorder.recording(withID: recordingID)?.recoveryDescription ?? "" }

    private func firstTransfer(failuresBefore: Int? = nil) -> BackgroundUploadMetadata {
        BackgroundUploadMetadata(
            recordingID: recordingID, ownerID: "owner-a", filename: "memo.m4a",
            objectKey: Self.objectKey, sizeBytes: 42, mimeType: "audio/mp4",
            contentType: "meeting", failedTransfers: failuresBefore
        )
    }

    private func failTransfer(_ transfer: BackgroundUploadMetadata? = nil) {
        uploader.receiveBackgroundUploadEvent(.failed(
            metadata: transfer ?? firstTransfer(),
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
        failTransfer(firstTransfer(failuresBefore: 5))

        let started = ContinuousClock.now
        await uploader.finishUrgentUploadWork()

        XCTAssertLessThan(ContinuousClock.now - started, .seconds(1), "A 60-second wait must not hold iOS")
        XCTAssertTrue(backgroundTime.held.isEmpty)
        try await Task.sleep(for: .seconds(2.5))
        XCTAssertEqual(server.presigns, 0, "Starting over at two seconds would send the file in a loop")
        XCTAssertEqual(state, .waitingForUpload)
    }

    /// Waiting offline sends nothing, so the first transfer starts with a clean count.
    /// Otherwise its first failure would wait a minute, longer than iOS keeps the app awake.
    func testTimeSpentOfflineDoesNotCountAsFailedTransfers() async throws {
        skipsWaits = true
        server.presignErrors = Array(repeating: URLError(.notConnectedToInternet), count: 5)
        recorder.markWaitingForUpload(recordingID)
        uploader.resumePendingWork()
        try await wait { transfers.count == 1 }
        XCTAssertEqual(waits, [2, 4, 8, 16, 32])

        failTransfer(try XCTUnwrap(transfers.first))
        XCTAssertEqual(backgroundTime.held.filter { $0.hasPrefix("retry-") }.count, 1)
        try await wait { transfers.count == 2 }
        XCTAssertEqual(waits.last, 2)
    }

    func testAFileThatStorageKeepsRefusingBacksOff() async throws {
        skipsWaits = true
        server.presignErrors = []
        failTransfer()
        for count in 1...4 {
            try await wait { transfers.count == count }
            failTransfer(try XCTUnwrap(transfers.last))
        }
        try await wait { transfers.count == 5 }
        XCTAssertEqual(waits, [2, 4, 8, 16, 32])
        XCTAssertEqual(transfers.map(\.failedTransfers), [1, 2, 3, 4, 5], "The next launch reads the count from here")
    }

    func testALateFailureDoesNotSendAnAcceptedRecordingAgain() async throws {
        uploader.resumePendingWork()
        try await wait { state == .serverProcessing }

        failTransfer()

        XCTAssertEqual(state, .serverProcessing)
        XCTAssertTrue(waits.isEmpty)
    }

    func testTheFailureCountTravelsWithATransferAndOlderTransfersStillDecode() throws {
        let data = try JSONEncoder().encode(firstTransfer(failuresBefore: 3))
        XCTAssertEqual(try JSONDecoder().decode(BackgroundUploadMetadata.self, from: data).failedTransfers, 3)

        // A transfer that the previous app version started has no count.
        var fields = try XCTUnwrap(JSONSerialization.jsonObject(with: data) as? [String: Any])
        fields["failedTransfers"] = nil
        let older = try JSONSerialization.data(withJSONObject: fields)
        XCTAssertNil(try JSONDecoder().decode(BackgroundUploadMetadata.self, from: older).failedTransfers)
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
            APIError.httpError(statusCode: 404, code: "upload_not_found", message: "The uploaded file is not in storage. Send it again."),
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

    /// A server from before `upload_not_found` gives this answer for a missing file too.
    func testAServerThatCannotCheckIsAskedAFewTimesThenThePersonDecides() async throws {
        skipsWaits = true
        server.presignErrors = []
        server.completionErrors = Array(
            repeating: APIError.httpError(statusCode: 502, code: "storage_error", message: "Uploaded object could not be verified"),
            count: 50
        )
        uploader.resumePendingWork()
        try await wait { state == .uploadFailed }

        XCTAssertEqual(server.completions.count, RecordingUploadCoordinator.maximumUnverifiedChecks)
        XCTAssertEqual(waits, [2, 4, 8, 16])
        XCTAssertTrue(row.contains("Try again to send it"), row)
        uploader.resumePendingWork()
        try await Task.sleep(for: .seconds(1.3))
        XCTAssertEqual(state, .uploadFailed, "Opening the app must not start over")
        XCTAssertTrue(transfers.isEmpty)

        uploader.queue(try XCTUnwrap(recorder.recording(withID: recordingID)))
        try await wait { transfers.count == 1 }
        XCTAssertEqual(state, .uploading)
    }

    func testAResultThatArrivesDuringTheCheckIsFinished() async throws {
        server.completionErrors = [URLError(.networkConnectionLost)]
        server.duringCompletion = { [unowned self] in
            uploader.receiveBackgroundUploadEvent(.completed(metadata: firstTransfer()))
        }
        uploader.resumePendingWork()
        try await wait { state == .serverProcessing }

        XCTAssertEqual(state, .serverProcessing)
        XCTAssertEqual(server.completions.count, 2)
        XCTAssertEqual(server.presigns, 0)
    }

    func testAResultThatArrivesWhileLookingForTheTransferIsFinished() async throws {
        lookups = [{ [] }, { [unowned self] in
            uploader.receiveBackgroundUploadEvent(.completed(metadata: firstTransfer()))
            return [recordingID]
        }]
        uploader.resumePendingWork()
        try await wait { state == .serverProcessing }

        XCTAssertEqual(state, .serverProcessing)
        XCTAssertEqual(server.completions, [Self.objectKey])
        XCTAssertEqual(server.presigns, 0)
    }

    func testATransferThatIsStillRunningIsLeftAlone() async throws {
        lookups = [{ [] }, { [unowned self] in [recordingID] }]
        uploader.resumePendingWork()
        try await wait { lookups.isEmpty }
        try await Task.sleep(for: .milliseconds(200))

        XCTAssertEqual(state, .uploading)
        XCTAssertTrue(server.completions.isEmpty)
        XCTAssertTrue(waits.isEmpty)
    }

    /// The lost reply may have made an item, so a new object could add a second one.
    func testAFailureThatArrivesDuringTheCheckDoesNotSendTheFileAgain() async throws {
        skipsWaits = true
        server.presignErrors = []
        server.completionErrors = [URLError(.networkConnectionLost)]
        server.duringCompletion = { [unowned self] in
            failTransfer()
            // Long enough for a retry to come due while the check is still running.
            try? await Task.sleep(for: .milliseconds(200))
        }
        uploader.resumePendingWork()
        try await wait { state == .serverProcessing }

        XCTAssertEqual(state, .serverProcessing)
        XCTAssertEqual(server.completions, [Self.objectKey, Self.objectKey])
        XCTAssertEqual(server.presigns, 0)
    }

    func testAFailureThatArrivesBetweenTwoChecksDoesNotSendTheFileAgain() async throws {
        server.presignErrors = []
        server.completionErrors = [URLError(.networkConnectionLost)]
        uploader.resumePendingWork()
        try await wait { waits == [2] }
        failTransfer()
        XCTAssertEqual(state, .uploading)
        try await wait { state == .serverProcessing }

        XCTAssertEqual(server.completions, [Self.objectKey, Self.objectKey])
        XCTAssertEqual(server.presigns, 0)
    }

    func testAFailureDuringTheCheckStillLeadsToOneResendWhenTheFileIsNotThere() async throws {
        server.presignErrors = []
        server.completionErrors = [
            APIError.httpError(statusCode: 404, code: "upload_not_found", message: "The uploaded file is not in storage. Send it again."),
        ]
        server.duringCompletion = { [unowned self] in failTransfer() }
        uploader.resumePendingWork()
        try await wait { transfers.count == 1 }

        XCTAssertEqual(transfers.count, 1)
        XCTAssertEqual(state, .uploading)

        // The server was never asked about the new object, so its failure counts.
        failTransfer(try XCTUnwrap(transfers.first))
        XCTAssertEqual(state, .waitingForUpload)
    }

    func testFinishingThatNeedsSignInSaysSo() async throws {
        server.completionErrors = [URLError(.networkConnectionLost), APIError.authenticationRequired(message: "Sign in")]
        server.duringCompletion = { [unowned self] in
            uploader.receiveBackgroundUploadEvent(.completed(metadata: firstTransfer()))
        }
        uploader.resumePendingWork()
        try await wait { row.contains("Sign in") }

        XCTAssertEqual(state, .finalizingUpload)
        XCTAssertEqual(row, "Upload is safe. Sign in to finish creating the transcription.")
    }

    func testACheckThatNeedsSignInSaysSoAndRunsAgainWhenTheAppOpens() async throws {
        server.completionErrors = [APIError.authenticationRequired(message: "Sign in")]
        uploader.resumePendingWork()
        try await wait { server.completions.count == 1 && row.contains("Sign in") }
        XCTAssertEqual(row, "Recording is safe on this iPhone. Sign in to finish sending it.")
        XCTAssertEqual(state, .uploading)

        uploader.resumePendingWork()
        try await wait { state == .serverProcessing }
        XCTAssertEqual(state, .serverProcessing)
        XCTAssertEqual(server.presigns, 0)
    }

    // MARK: A transcription that failed on the server

    /// The server took the recording and could not transcribe it.
    private func failTranscription() {
        recorder.markServerAccepted(recordingID, transcriptionID: "remote-1")
        recorder.markServerFailed(recordingID, message: "Transcription failed", invalidSource: false)
        server.presignErrors = []
    }

    private func tapRetry() async throws {
        await uploader.transcribe(try XCTUnwrap(recorder.recording(withID: recordingID)))
    }

    func testRetryingAFailedTranscriptionUsesTheCopyTheServerHas() async throws {
        failTranscription()
        server.itemAnswers = [.success("failed"), .success("processing")]
        try await tapRetry()

        XCTAssertEqual(server.retriedItems, ["remote-1"])
        XCTAssertEqual(server.presigns, 0, "Sending the file again would leave two items")
        XCTAssertEqual(state, .serverProcessing)
    }

    func testATranscriptionThatFinishedElsewhereIsNotRunAgain() async throws {
        failTranscription()
        server.itemAnswers = [.success("completed")]
        try await tapRetry()
        try await wait { state == nil }

        XCTAssertNil(state, "The transcript is ready, so the iPhone no longer needs its copy")
        XCTAssertEqual(server.retriedItems, [])
        XCTAssertEqual(server.presigns, 0)
    }

    func testARetryThatIsAlreadyRunningIsFollowed() async throws {
        failTranscription()
        server.itemAnswers = [.success("failed"), .success("processing")]
        server.retryError = APIError.httpError(statusCode: 409, code: "already_processing", message: "Busy")
        try await tapRetry()

        XCTAssertEqual(state, .serverProcessing)
        XCTAssertEqual(server.presigns, 0)
    }

    func testTheFileIsSentAgainOnlyWhenTheServerNoLongerHasIt() async throws {
        for gone in ["not_found", "storage_unavailable"] {
            failTranscription()
            transfers = []
            server.itemAnswers = gone == "not_found"
                ? [.failure(APIError.httpError(statusCode: 404, code: gone, message: "Gone"))]
                : [.success("failed")]
            server.retryError = APIError.httpError(statusCode: 400, code: gone, message: "Gone")
            try await tapRetry()
            try await wait { transfers.count == 1 }
            XCTAssertEqual(transfers.count, 1, gone)
        }
    }

    func testARetryWithoutAConnectionKeepsTheRecordingAndCanBeTappedAgain() async throws {
        failTranscription()
        try await tapRetry()
        XCTAssertEqual(state, .uploadFailed)
        XCTAssertEqual(server.presigns, 0)

        server.itemAnswers = [.success("failed"), .success("processing")]
        try await tapRetry()
        XCTAssertEqual(state, .serverProcessing)
    }
}
