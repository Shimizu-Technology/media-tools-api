import AVFoundation
import XCTest
@testable import MediaTools

private final class QuietActivities: RecordingActivityManaging {
    let areActivitiesEnabled = true
    func start(for recording: LocalRecording) async throws {}
    func update(recordingID: UUID, isPaused: Bool, isInterrupted: Bool, duration: TimeInterval) async {}
    func end(recordingID: UUID?, finalDuration: TimeInterval) async {}
}

private func samples(in url: URL) throws -> [Int16] {
    let file = try AVAudioFile(forReading: url, commonFormat: .pcmFormatInt16, interleaved: true)
    var result: [Int16] = []
    // One read can return less than was asked for.
    while file.framePosition < file.length {
        let buffer = try XCTUnwrap(AVAudioPCMBuffer(
            pcmFormat: file.processingFormat, frameCapacity: 65_536
        ))
        try file.read(into: buffer)
        guard buffer.frameLength > 0 else { break }
        let channel = try XCTUnwrap(buffer.int16ChannelData)
        result += UnsafeBufferPointer(start: channel[0], count: Int(buffer.frameLength))
    }
    return result
}

private func seconds(in url: URL) throws -> TimeInterval {
    let file = try AVAudioFile(forReading: url)
    return Double(file.length) / file.fileFormat.sampleRate
}

final class RecordingPartJoinerTests: XCTestCase {
    private var directory: URL!

    override func setUpWithError() throws {
        directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        try FileManager.default.createDirectory(at: directory, withIntermediateDirectories: true)
    }

    override func tearDown() { try? FileManager.default.removeItem(at: directory) }

    private func write(_ name: String, _ data: Data) throws -> URL {
        let url = directory.appendingPathComponent(name)
        try data.write(to: url)
        return url
    }

    private var joined: URL { directory.appendingPathComponent("joined.caf") }

    func testJoinKeepsEverySampleInOrderAndLeavesThePartsAlone() throws {
        let first = try write("1.caf", SimulatedCAF.data(samples: 40_000, value: 11))
        let second = try write("2.caf", SimulatedCAF.data(samples: 900_000, value: 22))
        let third = try write("3.caf", SimulatedCAF.data(samples: 3, value: 33))
        let before = try [first, second, third].map { try Data(contentsOf: $0) }

        try RecordingPartJoiner.join([first, second, third], into: joined)

        let expected = Array(repeating: Int16(11), count: 40_000)
            + Array(repeating: 22, count: 900_000) + [33, 33, 33]
        XCTAssertTrue(try samples(in: joined) == expected)
        XCTAssertEqual(try [first, second, third].map { try Data(contentsOf: $0) }, before)
        guard case .success = RecordingIntegrityValidator.validate(url: joined) else {
            return XCTFail("The joined file must be uploadable")
        }
    }

    /// A termination leaves the length unknown and can cut the last sample in half.
    func testJoinReadsPartsThatWereNeverFinished() throws {
        let cutOff = SimulatedCAF.data(samples: 100, value: 1, dataSizeIsUnknown: true) + Data([7])
        let first = try write("1.caf", cutOff)
        let second = try write("2.caf", SimulatedCAF.data(samples: 50, value: 2, dataSizeIsUnknown: true))
        try RecordingPartJoiner.join([first, second], into: joined)
        XCTAssertEqual(
            try samples(in: joined),
            Array(repeating: 1, count: 100) + Array(repeating: 2, count: 50)
        )
    }

    func testPartsThatCapturedNothingAreSkipped() throws {
        let missing = directory.appendingPathComponent("missing.caf")
        let empty = try write("empty.caf", Data())
        let audio = try write("audio.caf", SimulatedCAF.data(samples: 5, value: 4))
        // Only the newest part can be listed before its file exists.
        try RecordingPartJoiner.join([empty, audio, missing], into: joined)
        XCTAssertEqual(try samples(in: joined), [4, 4, 4, 4, 4])

        XCTAssertThrowsError(try RecordingPartJoiner.join([empty, missing], into: joined)) {
            XCTAssertEqual($0 as? RecordingPartJoinerError, .noAudio)
        }
        XCTAssertThrowsError(try RecordingPartJoiner.join([missing, audio], into: joined)) {
            XCTAssertEqual($0 as? RecordingPartJoinerError, .missingPart)
        }
    }

    func testAPartThatCannotBeReadFailsTheJoinInsteadOfBeingLeftOut() throws {
        let audio = try write("audio.caf", SimulatedCAF.data(samples: 5))
        let broken = try write("broken.caf", Data(repeating: 9, count: 50_000))
        XCTAssertThrowsError(try RecordingPartJoiner.join([audio, broken], into: joined))
        XCTAssertFalse(FileManager.default.fileExists(atPath: joined.path))
        XCTAssertTrue(FileManager.default.fileExists(atPath: broken.path))
    }
}

/// The simulated recorder finishes on an interruption and erases its file when it is
/// recorded with again, as `AVAudioRecorder` does. These check the saved audio itself,
/// because the state and the clock can look right while the audio is gone.
@MainActor
final class RecordingPartsTests: XCTestCase {
    private var directory: URL!
    private var store: RecordingStore!
    private var recorder: RecordingCoordinator!
    private var freeSpace: Int64 = 10 * 1_024 * 1_024 * 1_024

    override func setUp() async throws {
        directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        store = try RecordingStore(rootDirectory: directory)
        recorder = makeCoordinator()
    }

    override func tearDown() async throws {
        SimulatedPartRecorder.refusesToRecord = false
        if recorder.isRecording { recorder.stop() }
        recorder = nil
        try? FileManager.default.removeItem(at: directory)
    }

    private func makeCoordinator() -> RecordingCoordinator {
        RecordingCoordinator(
            store: store,
            simulatesCapture: true,
            activityManager: QuietActivities(),
            localAccountDefaults: UserDefaults(suiteName: "RecordingPartsTests.\(UUID().uuidString)")!,
            availableCapacity: { [unowned self] _ in MainActor.assumeIsolated { self.freeSpace } }
        )
    }

    private func post(_ type: AVAudioSession.InterruptionType, shouldResume: Bool = false) {
        let options: AVAudioSession.InterruptionOptions = shouldResume ? .shouldResume : []
        NotificationCenter.default.post(
            name: AVAudioSession.interruptionNotification,
            object: AVAudioSession.sharedInstance(),
            userInfo: [
                AVAudioSessionInterruptionTypeKey: type.rawValue,
                AVAudioSessionInterruptionOptionKey: options.rawValue,
            ]
        )
    }

    private func waitFor(_ state: RecordingCaptureState, line: UInt = #line) async {
        for _ in 0..<200 where recorder.captureState != state {
            try? await Task.sleep(for: .milliseconds(5))
        }
        XCTAssertEqual(recorder.captureState, state, line: line)
    }

    /// Waits for the recording clock rather than the wall clock, which a busy machine
    /// can let run ahead of it.
    private func capture(_ seconds: Double, line: UInt = #line) async {
        let target = recorder.duration + seconds
        for _ in 0..<1_000 where recorder.duration < target {
            try? await Task.sleep(for: .milliseconds(10))
        }
        XCTAssertGreaterThanOrEqual(recorder.duration, target, line: line)
    }

    private func settle() async { try? await Task.sleep(for: .milliseconds(50)) }

    /// The file holds at least all the time the clock counted.
    private func assertAudioMatchesClock(_ recording: LocalRecording, line: UInt = #line) throws {
        XCTAssertGreaterThan(
            try seconds(in: store.fileURL(for: recording)), recording.duration - 0.05, line: line
        )
    }

    private func takeCall() async {
        post(.began)
        await waitFor(.interrupted)
        post(.ended)
        await settle()
    }

    private var audioFiles: [String] {
        ((try? FileManager.default.contentsOfDirectory(atPath: directory.path)) ?? [])
            .filter { $0.hasSuffix(".caf") }.sorted()
    }

    private func current(line: UInt = #line) throws -> LocalRecording {
        try XCTUnwrap(recorder.pendingRecordings.first, line: line)
    }

    /// The reported bug: Resume restarted the clock and erased everything before the call.
    func testResumeAfterACallKeepsTheAudioFromBeforeIt() async throws {
        recorder.start(contentType: "meeting")
        await capture(1)
        await takeCall()
        let beforeCall = recorder.duration
        XCTAssertGreaterThanOrEqual(beforeCall, 1)

        XCTAssertTrue(recorder.resume())
        XCTAssertGreaterThanOrEqual(recorder.duration, beforeCall, "The clock carries on")
        await capture(0.5)
        recorder.stop()

        XCTAssertEqual(recorder.pendingRecordings.count, 1)
        let saved = try current()
        XCTAssertEqual(saved.state, .ready)
        XCTAssertTrue(saved.canUpload)
        XCTAssertFalse(saved.hasUnjoinedParts)
        XCTAssertGreaterThanOrEqual(saved.duration, 1.5)
        try assertAudioMatchesClock(saved)
        XCTAssertEqual(audioFiles, [saved.filename], "The parts are gone once joined")
        let reloaded = try store.loadRecordings()
        XCTAssertEqual(reloaded.map(\.filename), [saved.filename])
        XCTAssertEqual(reloaded.map(\.state), [.ready])
    }

    func testEveryPartSurvivesSeveralInterruptionsOfEachKind() async throws {
        recorder.start(contentType: "meeting")
        await capture(0.4)
        await takeCall()
        XCTAssertTrue(recorder.resume())
        await capture(0.4)
        post(.began)
        await waitFor(.interrupted)
        post(.ended, shouldResume: true)
        await waitFor(.recording)
        await capture(0.4)
        // Paused on purpose before the call.
        XCTAssertTrue(recorder.pause())
        post(.began)
        await waitFor(.interrupted)
        post(.ended, shouldResume: true)
        await waitFor(.paused)
        XCTAssertTrue(recorder.resume())
        await capture(0.4)
        XCTAssertEqual(try current().laterPartFilenames?.count, 3)
        recorder.stop()

        let saved = try current()
        XCTAssertGreaterThanOrEqual(saved.duration, 1.6)
        try assertAudioMatchesClock(saved)
    }

    func testADeliberatePauseStaysInOneFile() async throws {
        recorder.start(contentType: "meeting")
        await capture(0.4)
        XCTAssertTrue(recorder.pause())
        XCTAssertTrue(recorder.resume())
        await capture(0.4)
        XCTAssertFalse(try current().hasUnjoinedParts)
        recorder.stop()
        let saved = try current()
        XCTAssertGreaterThan(try seconds(in: store.fileURL(for: saved)), 0.7)
    }

    /// Resume tapped while the call still has the microphone.
    func testAResumeThatFailsLosesNothingAndCanBeTriedAgain() async throws {
        recorder.start(contentType: "meeting")
        await capture(0.5)
        post(.began)
        await waitFor(.interrupted)

        SimulatedPartRecorder.refusesToRecord = true
        XCTAssertFalse(recorder.resume())
        XCTAssertEqual(recorder.captureState, .interrupted)
        XCTAssertEqual(recorder.errorMessage, RecordingCoordinator.resumeBlockedMessage)
        XCTAssertFalse(try current().hasUnjoinedParts)
        XCTAssertEqual(audioFiles.count, 1)
        post(.ended)
        await settle()
        XCTAssertNil(recorder.resumeErrorMessage, "The call is over, so the hint says to resume")

        SimulatedPartRecorder.refusesToRecord = false
        XCTAssertTrue(recorder.resume())
        await capture(0.5)
        recorder.stop()
        let saved = try current()
        XCTAssertGreaterThanOrEqual(saved.duration, 1)
        try assertAudioMatchesClock(saved)
        XCTAssertNil(recorder.errorMessage)
    }

    /// The Lock Screen's Resume shows no error, so a refusal must not look like a pause
    /// that is ready to continue.
    func testARefusedResumeAfterPausingBeforeACallIsHeld() async throws {
        recorder.start(contentType: "meeting")
        await capture(0.3)
        XCTAssertTrue(recorder.pause())
        post(.began)
        await waitFor(.interrupted)
        post(.ended)
        await waitFor(.paused)
        SimulatedPartRecorder.refusesToRecord = true
        XCTAssertFalse(recorder.resume())
        XCTAssertEqual(recorder.captureState, .interrupted)
        XCTAssertTrue(recorder.isHeldAfterInterruption)
        XCTAssertEqual(recorder.resumeErrorMessage, RecordingCoordinator.resumeBlockedMessage)
    }

    func testATerminationBeforeTheNewPartHasAFileKeepsTheFirst() throws {
        var recording = store.makeRecording(contentType: "meeting")
        try SimulatedCAF.data(samples: 100, value: 1).write(to: store.fileURL(for: recording))
        recording.laterPartFilenames = [store.nextPartFilename(for: recording)]
        try store.saveRecordings([recording])
        let recovered = try XCTUnwrap(makeCoordinator().pendingRecordings.first)
        XCTAssertTrue(recovered.canUpload)
        XCTAssertEqual(try samples(in: store.fileURL(for: recovered)), Array(repeating: 1, count: 100))
    }

    func testStoppingDuringACallSavesWhatCameBeforeIt() async throws {
        recorder.start(contentType: "meeting")
        await capture(0.5)
        post(.began)
        await waitFor(.interrupted)
        recorder.stop()
        let saved = try current()
        XCTAssertEqual(saved.state, .ready)
        XCTAssertGreaterThan(try seconds(in: store.fileURL(for: saved)), 0.4)
    }

    func testATerminationAfterResumeRecoversBothSidesOfTheCall() async throws {
        recorder.start(contentType: "meeting")
        await capture(0.5)
        await takeCall()
        XCTAssertTrue(recorder.resume())
        await capture(0.3)
        // Pausing writes the simulated part, then a second launch reads the same folder.
        XCTAssertTrue(recorder.pause())
        let relaunched = makeCoordinator()

        let recovered = try XCTUnwrap(relaunched.pendingRecordings.first)
        XCTAssertEqual(relaunched.pendingRecordings.count, 1)
        XCTAssertEqual(recovered.state, .interrupted)
        XCTAssertTrue(recovered.canUpload)
        XCTAssertGreaterThan(try seconds(in: store.fileURL(for: recovered)), 0.7)
        XCTAssertEqual(audioFiles, [recovered.filename])
    }

    /// Terminated after the joined file was written and before the manifest named it.
    func testATerminationDuringTheJoinDoesNotRepeatAudio() throws {
        var recording = store.makeRecording(contentType: "meeting")
        try SimulatedCAF.data(samples: 100, value: 1).write(to: store.fileURL(for: recording))
        let part = store.nextPartFilename(for: recording)
        try SimulatedCAF.data(samples: 50, value: 2).write(to: directory.appendingPathComponent(part))
        recording.laterPartFilenames = [part]
        try store.saveRecordings([recording])
        _ = try store.joinParts(of: recording)
        XCTAssertEqual(audioFiles.count, 3)

        let recovered = try XCTUnwrap(makeCoordinator().pendingRecordings.first)
        XCTAssertEqual(
            try samples(in: store.fileURL(for: recovered)),
            Array(repeating: 1, count: 100) + Array(repeating: 2, count: 50)
        )
        XCTAssertEqual(audioFiles, [recovered.filename])
    }

    /// Terminated after the manifest named the joined file and before the parts were removed.
    func testLeftoverPartsAreRemovedOnTheNextLaunch() throws {
        var recording = store.makeRecording(contentType: "meeting")
        try SimulatedCAF.data(samples: 100).write(to: store.fileURL(for: recording))
        let part = store.nextPartFilename(for: recording)
        try SimulatedCAF.data(samples: 50).write(to: directory.appendingPathComponent(part))
        recording.laterPartFilenames = [part]
        var joined = try store.joinParts(of: recording)
        joined.state = .ready
        try store.saveRecordings([joined])

        _ = makeCoordinator()
        XCTAssertEqual(audioFiles, [joined.filename])
    }

    /// Made while the phone was locked, so it sits in its own file rather than the manifest.
    /// The parts may go only after that file does: read again, it would join what is left.
    func testAnUnmergedRecordingKeepsItsPartsUntilItsOwnFileIsGone() throws {
        var recording = store.makeRecording(contentType: "meeting")
        try SimulatedCAF.data(samples: 100, value: 1).write(to: store.fileURL(for: recording))
        let part = store.nextPartFilename(for: recording)
        try SimulatedCAF.data(samples: 50, value: 2).write(to: directory.appendingPathComponent(part))
        recording.laterPartFilenames = [part]
        try store.saveUnmergedRecording(recording)
        // An immutable file cannot be removed, so it stays behind after the join.
        let locked: [FileAttributeKey: Any] = [.immutable: true]
        let unmerged = directory.appendingPathComponent("unmerged-\(recording.id.uuidString.lowercased()).json")
        try FileManager.default.setAttributes(locked, ofItemAtPath: unmerged.path)
        defer { try? FileManager.default.setAttributes([.immutable: false], ofItemAtPath: unmerged.path) }

        _ = makeCoordinator()
        XCTAssertTrue(audioFiles.contains(recording.filename) && audioFiles.contains(part))

        try FileManager.default.setAttributes([.immutable: false], ofItemAtPath: unmerged.path)
        let recovered = try XCTUnwrap(makeCoordinator().pendingRecordings.first)
        XCTAssertEqual(
            try samples(in: store.fileURL(for: recovered)),
            Array(repeating: 1, count: 100) + Array(repeating: 2, count: 50)
        )
        XCTAssertEqual(audioFiles, [recovered.filename])
    }

    /// Build 18 accepts manifest versions 1 and 2 and would upload the first part alone.
    func testOnlyAManifestWithPartsIsClosedToOlderBuilds() throws {
        func savedVersion() throws -> Int? {
            let data = try Data(contentsOf: directory.appendingPathComponent("recordings.json"))
            return try (JSONSerialization.jsonObject(with: data) as? [String: Any])?["version"] as? Int
        }
        var recording = store.makeRecording(contentType: "meeting")
        try SimulatedCAF.data(samples: 1).write(to: store.fileURL(for: recording))
        try store.saveRecordings([recording])
        XCTAssertEqual(try savedVersion(), 2)
        recording.laterPartFilenames = [store.nextPartFilename(for: recording)]
        try store.saveRecordings([recording])
        XCTAssertEqual(try savedVersion(), 3)
        XCTAssertEqual(try store.loadRecordings().first?.laterPartFilenames, recording.laterPartFilenames)
    }

    func testPartsThatCannotBeJoinedAreKeptAndNeverUploadedAlone() async throws {
        recorder.start(contentType: "meeting")
        await capture(0.3)
        await takeCall()
        XCTAssertTrue(recorder.resume())
        await capture(0.3)
        await takeCall()
        let part = try XCTUnwrap(try current().laterPartFilenames?.first)
        let partURL = directory.appendingPathComponent(part)
        let good = try Data(contentsOf: partURL)
        try Data(repeating: 9, count: 50_000).write(to: partURL)
        recorder.stop()

        let kept = try current()
        XCTAssertEqual(kept.state, .invalid)
        XCTAssertFalse(kept.canUpload)
        XCTAssertEqual(kept.lastError, RecordingCoordinator.unjoinedPartsMessage)
        XCTAssertEqual(recorder.exportURLs(for: kept).count, 2)
        XCTAssertEqual(audioFiles.count, 2)
        guard case .failure(.unjoinedParts) = recorder.recheckInvalidRecording(kept.id) else {
            return XCTFail("Still unreadable")
        }

        // Once the cause is gone, the same recording joins on a tap.
        try good.write(to: partURL)
        guard case .success(let repaired) = recorder.recheckInvalidRecording(kept.id) else {
            return XCTFail("Every part can be read again")
        }
        XCTAssertTrue(repaired.canUpload)
        XCTAssertGreaterThan(try seconds(in: store.fileURL(for: repaired)), 0.5)
        XCTAssertEqual(audioFiles, [repaired.filename])
    }

    func testDeletingARecordingDeletesEveryPart() async throws {
        recorder.start(contentType: "meeting")
        await capture(0.2)
        await takeCall()
        XCTAssertTrue(recorder.resume())
        await capture(0.2)
        XCTAssertEqual(audioFiles.count, 2)
        let unrelated = directory.appendingPathComponent("other.caf")
        try SimulatedCAF.data(samples: 1).write(to: unrelated)
        try store.deleteFile(for: try current())
        XCTAssertEqual(audioFiles, ["other.caf"])
    }

    /// Changing your mind mid-recording leaves nothing behind, with or without a call.
    func testDiscardingWhileRecordingDeletesEverythingAndReadiesTheNext() async throws {
        recorder.start(contentType: "meeting")
        await capture(0.2)
        recorder.stop()
        let kept = try current()

        for state in [RecordingCaptureState.recording, .paused, .interrupted] {
            recorder.start(contentType: "meeting")
            await capture(0.2)
            await takeCall()
            if state != .interrupted {
                XCTAssertTrue(recorder.resume())
                await capture(0.2)
            }
            if state == .paused { XCTAssertTrue(recorder.pause()) }
            XCTAssertEqual(recorder.captureState, state)

            recorder.discardActiveRecording()
            XCTAssertEqual(recorder.captureState, .idle)
            XCTAssertEqual(recorder.duration, 0)
            XCTAssertNil(recorder.statusMessage, "Nothing was saved")
            XCTAssertNil(recorder.errorMessage)
            XCTAssertEqual(recorder.pendingRecordings, [kept])
            XCTAssertEqual(try store.loadRecordings().map(\.id), [kept.id])
            XCTAssertEqual(audioFiles, [kept.filename], "Discarded while \(state)")
        }
        XCTAssertEqual(makeCoordinator().pendingRecordings.map(\.id), [kept.id])
    }

    /// Terminated before the files went, or a file that would not delete. It may come back
    /// as a saved recording, but must never be sent without being asked for.
    func testADiscardThatCannotDeleteNeverUploadsByItself() async throws {
        recorder.setActiveOwnerID("owner-a")
        recorder.start(contentType: "meeting")
        XCTAssertEqual(try current().autoTranscribeRequested, true)
        await capture(0.2)
        let stuck = store.fileURL(for: try current())
        try FileManager.default.setAttributes([.immutable: true], ofItemAtPath: stuck.path)
        defer { try? FileManager.default.setAttributes([.immutable: false], ofItemAtPath: stuck.path) }

        recorder.discardActiveRecording()
        XCTAssertEqual(recorder.captureState, .idle)
        XCTAssertNotNil(recorder.errorMessage)
        XCTAssertFalse(try current().isWaitingForAutomaticTranscription)
        try FileManager.default.setAttributes([.immutable: false], ofItemAtPath: stuck.path)

        let restored = try XCTUnwrap(makeCoordinator().pendingRecordings.first)
        XCTAssertFalse(restored.isWaitingForAutomaticTranscription)
    }

    /// Terminated partway through a discard. What is left must not come back as a recording.
    func testAnInterruptedDeleteNeverLeavesAnUploadablePart() throws {
        var recording = store.makeRecording(contentType: "meeting")
        try SimulatedCAF.data(samples: 100).write(to: store.fileURL(for: recording))
        for _ in 0..<2 {
            let part = store.nextPartFilename(for: recording)
            try SimulatedCAF.data(samples: 50).write(to: directory.appendingPathComponent(part))
            recording.laterPartFilenames = (recording.laterPartFilenames ?? []) + [part]
        }
        try store.saveRecordings([recording])
        // The second part cannot be removed, so the delete stops there.
        let stuck = directory.appendingPathComponent(try XCTUnwrap(recording.laterPartFilenames?.first))
        try FileManager.default.setAttributes([.immutable: true], ofItemAtPath: stuck.path)
        XCTAssertThrowsError(try store.deleteFile(for: recording))
        try FileManager.default.setAttributes([.immutable: false], ofItemAtPath: stuck.path)
        XCTAssertFalse(FileManager.default.fileExists(atPath: store.fileURL(for: recording).path))
        XCTAssertEqual(audioFiles.count, 2)

        let left = try XCTUnwrap(makeCoordinator().pendingRecordings.first)
        XCTAssertEqual(left.state, .invalid)
        XCTAssertFalse(left.canUpload)
    }

    /// Before the first unlock after a restart, the manifest cannot be read.
    func testPartsStayUntilTheManifestNamesTheJoinedFile() async throws {
        let manifest = directory.appendingPathComponent("recordings.json")
        try Data("locked".utf8).write(to: manifest)
        recorder = makeCoordinator()
        recorder.start(contentType: "meeting")
        await capture(0.3)
        await takeCall()
        XCTAssertTrue(recorder.resume())
        await capture(0.3)
        recorder.stop()
        let saved = try current()
        XCTAssertEqual(saved.state, .ready)
        XCTAssertEqual(audioFiles.count, 3, "Both parts and the joined file")

        try FileManager.default.removeItem(at: manifest)
        recorder.retryRestorationIfNeeded()
        XCTAssertEqual(audioFiles, [saved.filename])
        XCTAssertEqual(try store.loadRecordings().map(\.filename), [saved.filename])
        try assertAudioMatchesClock(saved)
    }

    /// Terminated after the manifest took the joined recording and before its journal went.
    func testAStaleJournalNeverReplacesAFinishedRecording() throws {
        let (recording, part) = try makeTwoParts()
        var joined = try store.joinParts(of: recording)
        joined.state = .ready
        try store.saveRecordings([joined])
        try store.saveUnmergedRecording(recording)
        // Joining again would now fail, and would first delete the finished file.
        try Data(repeating: 7, count: 9_000).write(to: directory.appendingPathComponent(part))

        let restored = makeCoordinator().pendingRecordings
        XCTAssertEqual(restored.map(\.filename), [joined.filename])
        XCTAssertEqual(restored.first?.state, .ready)
        XCTAssertEqual(
            try samples(in: store.fileURL(for: joined)),
            Array(repeating: 1, count: 100) + Array(repeating: 2, count: 50)
        )
        XCTAssertEqual(audioFiles, [joined.filename])
    }

    /// The manifest can also be the older copy, from before a call added a part.
    func testAJournalWithMorePartsThanTheManifestKeepsThemAll() throws {
        let (recording, _) = try makeTwoParts()
        var older = recording
        older.laterPartFilenames = nil
        try store.saveRecordings([older])
        try store.saveUnmergedRecording(recording)

        let restored = try XCTUnwrap(makeCoordinator().pendingRecordings.first)
        XCTAssertEqual(
            try samples(in: store.fileURL(for: restored)),
            Array(repeating: 1, count: 100) + Array(repeating: 2, count: 50)
        )
    }

    private func makeTwoParts() throws -> (LocalRecording, String) {
        var recording = store.makeRecording(contentType: "meeting")
        try SimulatedCAF.data(samples: 100, value: 1).write(to: store.fileURL(for: recording))
        let part = store.nextPartFilename(for: recording)
        try SimulatedCAF.data(samples: 50, value: 2).write(to: directory.appendingPathComponent(part))
        recording.laterPartFilenames = [part]
        return (recording, part)
    }

    /// Joining needs room for a whole new file, so capture stops while there still is some.
    func testLowStorageLeavesRoomToJoin() async throws {
        recorder.start(contentType: "meeting")
        await capture(0.3)
        await takeCall()
        XCTAssertTrue(recorder.resume())
        await capture(0.3)
        XCTAssertTrue(recorder.pause())
        let recording = try current()
        let needed = store.bytesNeededToJoin(recording)
        let sizes = try store.partURLs(for: recording).map { try Data(contentsOf: $0).count }
        XCTAssertEqual(sizes.count, 2)
        XCTAssertEqual(needed, Int64(sizes.reduce(0, +)), "The first part counts too")
        XCTAssertTrue(recorder.resume())

        freeSpace = RecordingCoordinator.criticalRecordingCapacityBytes + needed
        recorder.enforceStorageSafetyIfNeeded(force: true)
        XCTAssertTrue(recorder.isRecording)
        freeSpace -= 1
        recorder.enforceStorageSafetyIfNeeded(force: true)
        XCTAssertFalse(recorder.isRecording)
        XCTAssertEqual(try current().state, .ready)
    }

    func testAManifestFromBuild18StillLoads() throws {
        let recording = store.makeRecording(contentType: "meeting")
        let encoder = JSONEncoder()
        encoder.dateEncodingStrategy = .iso8601
        let json = try XCTUnwrap(String(data: encoder.encode(recording), encoding: .utf8))
        XCTAssertFalse(json.contains("laterPartFilenames"), "Unchanged on disk without an interruption")
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .iso8601
        XCTAssertFalse(try decoder.decode(LocalRecording.self, from: Data(json.utf8)).hasUnjoinedParts)
    }
}

/// The same journeys with the real `AVAudioRecorder`. They need microphone access, so
/// they are skipped until it is granted:
/// `xcrun simctl privacy <udid> grant microphone com.ShimizuTechnology.MediaTools`
@MainActor
final class RecordingRealMicrophoneTests: XCTestCase {
    private func run(pauseFirst: Bool, shouldResume: Bool, call: Bool = true) async throws {
        try XCTSkipUnless(
            AVAudioApplication.shared.recordPermission == .granted,
            "Microphone access is not granted on this simulator"
        )
        let directory = FileManager.default.temporaryDirectory.appendingPathComponent(UUID().uuidString)
        defer { try? FileManager.default.removeItem(at: directory) }
        let store = try RecordingStore(rootDirectory: directory)
        let recorder = RecordingCoordinator(
            store: store, simulatesCapture: false, activityManager: QuietActivities(),
            localAccountDefaults: UserDefaults(suiteName: "RealMicrophone.\(UUID().uuidString)")!
        )
        func post(_ type: AVAudioSession.InterruptionType, _ options: AVAudioSession.InterruptionOptions = []) {
            NotificationCenter.default.post(
                name: AVAudioSession.interruptionNotification, object: AVAudioSession.sharedInstance(),
                userInfo: [
                    AVAudioSessionInterruptionTypeKey: type.rawValue,
                    AVAudioSessionInterruptionOptionKey: options.rawValue,
                ]
            )
        }
        recorder.start(contentType: "meeting")
        try await Task.sleep(for: .seconds(3))
        XCTAssertEqual(recorder.captureState, .recording)
        if pauseFirst { XCTAssertTrue(recorder.pause()) }
        if call { post(.began) }
        try await Task.sleep(for: .seconds(1))
        let beforeCall = recorder.duration
        XCTAssertGreaterThan(beforeCall, 2)
        if call { post(.ended, shouldResume ? .shouldResume : []) }
        try await Task.sleep(for: .milliseconds(500))
        if shouldResume {
            XCTAssertEqual(recorder.captureState, .recording, "Resumes with no tap")
        } else {
            XCTAssertTrue(recorder.resume())
        }
        try await Task.sleep(for: .seconds(2))
        XCTAssertGreaterThan(recorder.duration, beforeCall + 1)
        recorder.stop()

        let saved = try XCTUnwrap(recorder.pendingRecordings.first)
        XCTAssertEqual(saved.state, .ready)
        let audio = try seconds(in: store.fileURL(for: saved))
        print("real microphone: before call \(beforeCall)s, clock \(saved.duration)s, audio \(audio)s")
        XCTAssertGreaterThan(audio, beforeCall + 1)
        XCTAssertEqual(audio, saved.duration, accuracy: 0.8)
    }

    func testResumeAfterACall() async throws { try await run(pauseFirst: false, shouldResume: false) }
    func testAutomaticResumeAfterACall() async throws { try await run(pauseFirst: false, shouldResume: true) }
    func testPauseAndResumeWithNoCall() async throws { try await run(pauseFirst: true, shouldResume: false, call: false) }
    func testPausedBeforeTheCall() async throws { try await run(pauseFirst: true, shouldResume: false) }
}
