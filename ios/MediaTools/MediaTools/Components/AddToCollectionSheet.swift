import SwiftUI

/// Files an item into a collection, or, given the collection it is in, moves it out of
/// that one and into another.
struct AddToCollectionSheet: View {
    let itemType: String
    let itemId: String
    var moving: CollectionMembership? = nil
    let onDismiss: () -> Void

    @State private var service = MediaToolsService.shared
    @State private var isAdding = false
    @State private var addedTo: String?
    @State private var showCreateNew = false
    @State private var newName = ""
    @State private var error: String?

    private var reference: LibraryReference {
        LibraryReference(itemType: itemType, itemId: itemId)
    }

    /// Where it already is, so a second tap there isn't mistaken for filing it.
    private var currentCollectionIDs: Set<String> {
        Set(service.collections(for: reference).map(\.id))
    }

    private var choices: [Collection] {
        service.collections.filter { $0.id != moving?.collectionID }
    }

    var body: some View {
        NavigationStack {
            List {
                if choices.isEmpty {
                    ContentUnavailableView(
                        "No Collections",
                        systemImage: "folder",
                        description: Text(moving == nil
                            ? "Create your first collection below."
                            : "Create another collection below to move this into.")
                    )
                    .listRowBackground(Color.clear)
                }

                if let error {
                    Section {
                        InlineError(error)
                            .listRowBackground(Color.clear)
                    }
                }

                Section {
                    ForEach(choices) { collection in
                        collectionRow(collection)
                    }
                }

                Section {
                    if showCreateNew {
                        HStack(spacing: 8) {
                            TextField("Collection name", text: $newName)
                                .submitLabel(.done)
                                .onSubmit {
                                    guard !newName.isEmpty else { return }
                                    Task { await createAndAdd() }
                                }
                            Button("Create") {
                                Task { await createAndAdd() }
                            }
                            .buttonStyle(QuietButtonStyle())
                            .disabled(newName.isEmpty || isAdding)
                        }
                        .frame(minHeight: 44)
                        .listRowBackground(Theme.surface)
                    } else {
                        Button {
                            showCreateNew = true
                        } label: {
                            Label("New Collection", systemImage: "plus")
                                .foregroundStyle(Theme.accentText)
                                .frame(minHeight: 44)
                        }
                        .listRowBackground(Theme.surface)
                    }
                }
            }
            .themedListBackground()
            .navigationTitle(moving == nil ? "Add to Collection" : "Move to Collection")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Done") { onDismiss() }
                }
            }
            .task {
                await service.loadCollections()
            }
        }
    }

    private func collectionRow(_ collection: Collection) -> some View {
        let isAlreadyIn = currentCollectionIDs.contains(collection.id)
        return Button {
            Task { await addTo(collection) }
        } label: {
            HStack(spacing: 12) {
                VStack(alignment: .leading, spacing: 2) {
                    Text(collection.name)
                        .font(.body)
                        .foregroundStyle(Theme.text)
                    if isAlreadyIn {
                        Text("Already in this collection")
                            .font(.footnote)
                            .foregroundStyle(Theme.textSecondary)
                    } else if let count = collection.itemCount {
                        Text("\(count) item\(count == 1 ? "" : "s")")
                            .font(.footnote)
                            .foregroundStyle(Theme.textSecondary)
                    }
                }
                Spacer()
                if addedTo == collection.id || isAlreadyIn {
                    Image(systemName: "checkmark")
                        .foregroundStyle(Theme.accentText)
                        .accessibilityLabel(isAlreadyIn ? "Already added" : "Added")
                }
            }
            .frame(minHeight: 44)
            .contentShape(Rectangle())
        }
        .buttonStyle(.plain)
        .disabled(isAdding || (isAlreadyIn && moving == nil))
        .listRowBackground(Theme.surface)
    }

    private func addTo(_ collection: Collection) async {
        isAdding = true
        error = nil
        defer { isAdding = false }
        var filed = false
        do {
            // Always sent, even where this device thinks the item already is: that can be
            // stale, and a move must never remove it from the old one without a home.
            // The server ignores a duplicate.
            try await service.addToCollection(collection.id, itemType: itemType, itemId: itemId)
            filed = true
            try await leaveSourceCollection()
            addedTo = collection.id
            Haptics.success()

            try? await Task.sleep(for: .seconds(0.8))
            onDismiss()
        } catch {
            self.error = failureMessage(error, filedInto: filed ? collection.name : nil)
            Haptics.error()
        }
    }

    private func createAndAdd() async {
        let name = newName.trimmingCharacters(in: .whitespacesAndNewlines)
        guard !name.isEmpty else { return }
        isAdding = true
        error = nil
        defer { isAdding = false }
        var filed = false
        do {
            let collection = try await service.createCollection(name: name)
            try await service.addToCollection(collection.id, itemType: itemType, itemId: itemId)
            filed = true
            try await leaveSourceCollection()
            addedTo = collection.id
            newName = ""
            showCreateNew = false
            await service.loadCollections()
            Haptics.success()

            try? await Task.sleep(for: .seconds(0.8))
            onDismiss()
        } catch {
            self.error = failureMessage(error, filedInto: filed ? name : nil)
            Haptics.error()
        }
    }

    /// Moving adds first and removes second, so a failure in between leaves the item in
    /// both collections rather than in neither.
    private func leaveSourceCollection() async throws {
        guard let moving else { return }
        try await service.removeFromCollection(
            moving.collectionID,
            membershipID: moving.membershipID,
            reference: reference
        )
    }

    private func failureMessage(_ error: Error, filedInto destination: String?) -> String {
        guard let moving, let destination else { return error.localizedDescription }
        return "Added to \(destination), but it is still in \(moving.collectionName) too. \(error.localizedDescription)"
    }
}
