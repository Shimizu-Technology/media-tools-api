import XCTest
@testable import MediaTools

/// A rename shows in every list straight away, before the refresh that confirms it.
@MainActor
final class LibraryRenameTests: XCTestCase {
    private func item(_ id: String, title: String) -> LibraryListItem {
        LibraryListItem(
            id: id, itemType: "audio", title: title, subtitle: "", status: "completed",
            wordCount: 0, duration: 0, pageCount: 0, summaryStatus: "", favorite: false,
            archived: false, tags: [], createdAt: nil
        )
    }

    private func response(_ items: [LibraryListItem]) -> LibraryListResponse {
        LibraryListResponse(data: items, page: 1, perPage: 20, totalItems: items.count, totalPages: 1)
    }

    func testTheLibraryShowsARenameAtOnce() async {
        let rows = [item("a", title: "Planning call"), item("b", title: "Standup")]
        let model = LibraryViewModel(loadPage: { _, _ in self.response(rows) })
        await model.refresh()

        model.apply(LibraryRename(
            reference: LibraryReference(itemType: "audio", itemId: "a"),
            title: "Planning call with the bank"
        ))
        XCTAssertEqual(model.items.map(\.displayTitle), ["Planning call with the bank", "Standup"])
    }

    func testHomeShowsARenameAtOnce() async {
        let home = HomeViewModel(
            load: { self.response([self.item("a", title: "Planning call")]) },
            loadFailures: { self.response([]) }
        )
        await home.refresh()

        home.apply(LibraryRename(
            reference: LibraryReference(itemType: "audio", itemId: "a"),
            title: "Planning call with the bank"
        ))
        XCTAssertEqual(home.recent.first?.displayTitle, "Planning call with the bank")
    }

    /// Renaming twice to the same name is two renames, so both reach the lists.
    func testEachRenameIsItsOwnChange() {
        let reference = LibraryReference(itemType: "audio", itemId: "a")
        XCTAssertNotEqual(
            LibraryRename(reference: reference, title: "Same"),
            LibraryRename(reference: reference, title: "Same")
        )
    }

    func testReturnSavesWhereverTheCursorIs() {
        XCTAssertEqual(RenameRecordingSheet.newlineEdit(from: "Call", to: "Call\n"), .returnKey)
        XCTAssertEqual(RenameRecordingSheet.newlineEdit(from: "Call", to: "Ca\nll"), .returnKey)
        XCTAssertNil(RenameRecordingSheet.newlineEdit(from: "Call", to: "Call with Sam"))
    }

    func testPastedLineBreaksBecomeSpaces() {
        XCTAssertEqual(RenameRecordingSheet.newlineEdit(from: "", to: "A\n\nB"), .paste("A  B"))
        XCTAssertEqual(RenameRecordingSheet.newlineEdit(from: "", to: "A\r\n\r\nB"), .paste("A  B"))
    }
}
