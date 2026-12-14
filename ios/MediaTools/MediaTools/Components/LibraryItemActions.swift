import SwiftUI

/// What a long press on an item offers, the same in the Library, on Home, and in a
/// collection, so that renaming and filing never needs the item opened first.
enum LibraryItemAction {
    case rename
    case addToCollection
    case moveToCollection
    case removeFromCollection
    case toggleStar
    case toggleArchive
    case delete
}

/// An item seen from inside a collection, which is what moving it out or removing it
/// needs: the server removes the collection's own row for it, not the item.
struct CollectionMembership: Hashable {
    let collectionID: String
    let collectionName: String
    let membershipID: String
}

/// An item and what is known about it where it was pressed.
struct LibraryItemActionTarget: Identifiable {
    let reference: LibraryReference
    let title: String
    let status: String
    /// Nil where the row doesn't say, as in a collection, which leaves the choice out.
    var favorite: Bool?
    var archived: Bool?
    var membership: CollectionMembership?

    var id: String { reference.id }

    /// The server renames recordings only.
    var canRename: Bool { reference.itemType == "audio" }
    var isStillProcessing: Bool { status == "pending" || status == "processing" }

    init(_ item: LibraryListItem) {
        reference = item.reference
        title = item.displayTitle
        status = item.status
        favorite = item.favorite
        archived = item.archived
    }

    init(_ item: CollectionItem, in membership: CollectionMembership) {
        reference = LibraryReference(itemType: item.itemType, itemId: item.itemId)
        title = item.itemTitle ?? item.itemId
        status = item.itemStatus ?? ""
        self.membership = membership
    }
}

struct LibraryItemActionRequest: Identifiable {
    let id = UUID()
    let target: LibraryItemActionTarget
    let action: LibraryItemAction
}

/// The contents of an item's context menu.
struct LibraryItemMenu: View {
    let target: LibraryItemActionTarget
    let perform: (LibraryItemAction) -> Void

    var body: some View {
        Section {
            if target.canRename {
                Button { perform(.rename) } label: {
                    Label("Rename", systemImage: "pencil")
                }
            }
            if let membership = target.membership {
                Button { perform(.moveToCollection) } label: {
                    Label("Move to Another Collection", systemImage: "folder")
                }
                Button { perform(.removeFromCollection) } label: {
                    Label("Remove from \(membership.collectionName)", systemImage: "folder.badge.minus")
                }
            } else {
                Button { perform(.addToCollection) } label: {
                    Label("Add to Collection", systemImage: "folder.badge.plus")
                }
            }
        }

        if target.favorite != nil || target.archived != nil {
            Section {
                if let favorite = target.favorite {
                    Button { perform(.toggleStar) } label: {
                        Label(favorite ? "Remove Star" : "Star", systemImage: favorite ? "star.slash" : "star")
                    }
                }
                if let archived = target.archived {
                    Button { perform(.toggleArchive) } label: {
                        Label(
                            archived ? "Unarchive" : "Archive",
                            systemImage: archived ? "tray.and.arrow.up" : "archivebox"
                        )
                    }
                }
            }
        }

        Section {
            Button(role: .destructive) { perform(.delete) } label: {
                Label("Delete", systemImage: "trash")
            }
        }
    }
}

extension View {
    /// Carries out what a row's menu asked for. Each change reaches every list through
    /// the service, as a change made from an item's own screen does.
    func libraryItemActions(_ request: Binding<LibraryItemActionRequest?>) -> some View {
        modifier(LibraryItemActionsModifier(request: request))
    }
}

private struct LibraryItemActionsModifier: ViewModifier {
    @Binding var request: LibraryItemActionRequest?
    @State private var renameTarget: LibraryItemActionTarget?
    @State private var collectionTarget: LibraryItemActionTarget?
    @State private var deleteTarget: LibraryItemActionTarget?
    @State private var failure: String?

    private let service = MediaToolsService.shared

    func body(content: Content) -> some View {
        content
            .onChange(of: request?.id) { _, _ in
                guard let request else { return }
                self.request = nil
                handle(request)
            }
            .sheet(item: $renameTarget) { target in
                RenameRecordingSheet(
                    currentTitle: target.title,
                    isAwaitingGeneratedTitle: target.isStillProcessing
                ) { name in
                    _ = try await service.renameAudioItem(target.reference.itemId, name: name)
                }
            }
            .sheet(item: $collectionTarget) { target in
                AddToCollectionSheet(
                    itemType: target.reference.collectionItemType,
                    itemId: target.reference.itemId,
                    moving: target.membership,
                    onDismiss: { collectionTarget = nil }
                )
            }
            .confirmationDialog(
                "Delete This Item?",
                isPresented: Binding(
                    get: { deleteTarget != nil },
                    set: { if !$0 { deleteTarget = nil } }
                ),
                titleVisibility: .visible,
                presenting: deleteTarget
            ) { target in
                Button("Delete", role: .destructive) {
                    Task { await delete(target) }
                }
                Button("Cancel", role: .cancel) {}
            } message: { _ in
                Text("This permanently removes the selected content and cannot be undone.")
            }
            .alert(
                "Couldn’t Update",
                isPresented: Binding(get: { failure != nil }, set: { if !$0 { failure = nil } })
            ) {
                Button("OK", role: .cancel) { failure = nil }
            } message: {
                Text(failure ?? "")
            }
    }

    private func handle(_ request: LibraryItemActionRequest) {
        let target = request.target
        switch request.action {
        case .rename:
            renameTarget = target
        case .addToCollection, .moveToCollection:
            collectionTarget = target
        case .removeFromCollection:
            guard let membership = target.membership else { return }
            run {
                try await service.removeFromCollection(
                    membership.collectionID,
                    membershipID: membership.membershipID,
                    reference: target.reference
                )
            }
        case .toggleStar:
            run {
                _ = try await service.updateLibraryPreferences(
                    target.reference,
                    updates: UpdateLibraryPreferencesRequest(favorite: !(target.favorite ?? false))
                )
            }
        case .toggleArchive:
            run {
                _ = try await service.updateLibraryPreferences(
                    target.reference,
                    updates: UpdateLibraryPreferencesRequest(archived: !(target.archived ?? false))
                )
            }
        case .delete:
            deleteTarget = target
        }
    }

    private func run(_ change: @escaping () async throws -> Void) {
        Task {
            do {
                try await change()
                Haptics.light()
            } catch {
                failure = error.localizedDescription
                Haptics.error()
            }
        }
    }

    private func delete(_ target: LibraryItemActionTarget) async {
        deleteTarget = nil
        do {
            try await service.deleteLibraryItem(target.reference)
            SpotlightService.removeLibraryItems([target.reference])
            Haptics.success()
        } catch {
            failure = error.localizedDescription
            Haptics.error()
        }
    }
}
