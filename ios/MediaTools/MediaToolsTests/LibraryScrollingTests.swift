import XCTest
@testable import MediaTools

/// Answers page requests one at a time, when the test says so.
@MainActor
private final class HeldPages {
    private var waiting: [CheckedContinuation<LibraryListResponse, Error>] = []
    private(set) var requestedPages: [Int] = []

    func next(_ page: Int) async throws -> LibraryListResponse {
        requestedPages.append(page)
        return try await withCheckedThrowingContinuation { waiting.append($0) }
    }

    func release(_ response: LibraryListResponse) {
        guard !waiting.isEmpty else { return XCTFail("Nothing is waiting for a page") }
        waiting.removeFirst().resume(returning: response)
    }

    /// Fails the test rather than hanging when the request never comes.
    func waitForRequest(_ count: Int, file: StaticString = #filePath, line: UInt = #line) async {
        for _ in 0..<500 where requestedPages.count < count || waiting.isEmpty {
            await Task.yield()
        }
        XCTAssertGreaterThanOrEqual(requestedPages.count, count, "No request \(count)", file: file, line: line)
    }
}

@MainActor
final class LibraryScrollingTests: XCTestCase {
    private func page(_ number: Int, _ ids: [String], totalPages: Int) -> LibraryListResponse {
        LibraryListResponse(
            data: ids.map { id in
                LibraryListItem(
                    id: id, itemType: "audio", title: id, subtitle: "", status: "completed",
                    wordCount: 0, duration: 0, pageCount: 0, summaryStatus: "", favorite: false,
                    archived: false, tags: [], createdAt: nil
                )
            },
            page: number, perPage: 2, totalItems: totalPages * 2, totalPages: totalPages
        )
    }

    /// Coming back from a recording refreshes the list. Reaching its end during that
    /// refresh used to leave it there for good: paging waited for the refresh, and the
    /// last rows had already appeared, so nothing asked for the next page again.
    func testTheNextPageStillLoadsWhenTheEndCameIntoViewDuringARefresh() async {
        let held = HeldPages()
        let model = LibraryViewModel(pageSize: 2, loadPage: { number, _ in try await held.next(number) })

        let first = Task { await model.refresh() }
        await held.waitForRequest(1)
        held.release(page(1, ["a", "b"], totalPages: 3))
        await first.value

        let refresh = Task { await model.refresh() }
        await held.waitForRequest(2)
        await model.prefetchIfNeeded(after: model.items[1].reference)
        XCTAssertEqual(held.requestedPages, [1, 1], "Paging waits for the refresh")

        held.release(page(1, ["a", "b"], totalPages: 3))
        await held.waitForRequest(3)
        XCTAssertEqual(held.requestedPages, [1, 1, 2])
        held.release(page(2, ["c", "d"], totalPages: 3))
        await refresh.value
        XCTAssertEqual(model.items.map(\.id), ["a", "b", "c", "d"])
    }

    /// A rename or move invalidates the list while the next page is on its way, which
    /// throws that page away. The refresh that follows still has to fetch it.
    func testAPageThrownAwayByAChangeIsFetchedAgainAfterTheRefresh() async {
        let held = HeldPages()
        let model = LibraryViewModel(pageSize: 2, loadPage: { number, _ in try await held.next(number) })

        let first = Task { await model.refresh() }
        await held.waitForRequest(1)
        held.release(page(1, ["a", "b"], totalPages: 3))
        await first.value

        let paging = Task { await model.prefetchIfNeeded(after: model.items[1].reference) }
        await held.waitForRequest(2)
        model.invalidate()
        held.release(page(2, ["c", "d"], totalPages: 3))
        await paging.value
        XCTAssertEqual(model.items.map(\.id), ["a", "b"], "The stale page did not land")

        let refresh = Task { await model.refresh() }
        await held.waitForRequest(3)
        held.release(page(1, ["a", "b"], totalPages: 3))
        await held.waitForRequest(4)
        XCTAssertEqual(held.requestedPages, [1, 2, 1, 2])
        held.release(page(2, ["c", "d"], totalPages: 3))
        await refresh.value
        XCTAssertEqual(model.items.map(\.id), ["a", "b", "c", "d"])
    }

    /// A new filter or search starts over; the old list's wish for more does not carry.
    func testANewQueryDropsAPageAskedForUnderTheOldOne() async {
        let held = HeldPages()
        let model = LibraryViewModel(pageSize: 2, loadPage: { number, _ in try await held.next(number) })

        let first = Task { await model.refresh() }
        await held.waitForRequest(1)
        held.release(page(1, ["a", "b"], totalPages: 3))
        await first.value

        let refresh = Task { await model.refresh() }
        await held.waitForRequest(2)
        await model.prefetchIfNeeded(after: model.items[1].reference)

        model.selectedChip = .recordings
        let filtered = Task { await model.loadIfNeeded(for: model.query) }
        await held.waitForRequest(3)
        held.release(page(1, ["a", "b"], totalPages: 3))
        await refresh.value
        held.release(page(1, ["x", "y"], totalPages: 3))
        await filtered.value

        XCTAssertEqual(held.requestedPages, [1, 1, 1])
        XCTAssertEqual(model.items.map(\.id), ["x", "y"])
    }
}

private final class NoLiveActivities: RecordingActivityManaging {
    let areActivitiesEnabled = true
    func start(for recording: LocalRecording) async throws {}
    func update(recordingID: UUID, isPaused: Bool, isInterrupted: Bool, duration: TimeInterval) async {}
    func end(recordingID: UUID?, finalDuration: TimeInterval) async {}
}

/// Home and the Library redraw whenever a saved recording changes, so an upload must
/// not change one on every progress callback.
@MainActor
final class UploadProgressPublishingTests: XCTestCase {
    func testOnlyAChangeOfAWholePercentLands() throws {
        let directory = FileManager.default.temporaryDirectory
            .appendingPathComponent(UUID().uuidString, isDirectory: true)
        defer { try? FileManager.default.removeItem(at: directory) }
        let suiteName = "UploadProgressPublishingTests.\(UUID().uuidString)"
        let defaults = try XCTUnwrap(UserDefaults(suiteName: suiteName))
        defer { defaults.removePersistentDomain(forName: suiteName) }
        let recorder = RecordingCoordinator(
            store: try RecordingStore(rootDirectory: directory),
            simulatesCapture: true,
            activityManager: NoLiveActivities(),
            localAccountDefaults: defaults,
            availableCapacity: { _ in 10 * 1_024 * 1_024 * 1_024 }
        )
        recorder.start(contentType: "general")
        recorder.stop()
        let id = try XCTUnwrap(recorder.pendingRecordings.first?.id)
        func progress() -> Double? { recorder.recording(withID: id)?.uploadProgress }

        recorder.updateUploadProgress(id, progress: 0.501)
        XCTAssertEqual(progress(), 0.501)
        recorder.updateUploadProgress(id, progress: 0.5049)
        XCTAssertEqual(progress(), 0.501, "Still 50 percent")
        recorder.updateUploadProgress(id, progress: 0.512)
        XCTAssertEqual(progress(), 0.512)
        recorder.updateUploadProgress(id, progress: 0.9995)
        recorder.updateUploadProgress(id, progress: 1)
        XCTAssertEqual(progress(), 1, "The end always lands")
    }
}
