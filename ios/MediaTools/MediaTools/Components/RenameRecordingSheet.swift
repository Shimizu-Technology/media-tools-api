import SwiftUI

/// A rename is usually an addition to the generated title, such as who a call was with,
/// so the field opens focused with the cursor after the last word, and wraps to show the
/// whole title. Return saves.
struct RenameRecordingSheet: View {
    let currentTitle: String
    /// Still being transcribed, so the generated title has not arrived yet.
    let isAwaitingGeneratedTitle: Bool
    let onSave: (String) async throws -> Void

    @Environment(\.dismiss) private var dismiss
    @State private var name: String
    @State private var selection: TextSelection?
    @State private var isSaving = false
    @State private var error: String?
    @FocusState private var isFocused: Bool

    /// The server's limit.
    private static let maximumLength = 500

    init(
        currentTitle: String,
        isAwaitingGeneratedTitle: Bool = false,
        onSave: @escaping (String) async throws -> Void
    ) {
        self.currentTitle = currentTitle
        self.isAwaitingGeneratedTitle = isAwaitingGeneratedTitle
        self.onSave = onSave
        _name = State(initialValue: currentTitle)
    }

    private var trimmedName: String {
        name.trimmingCharacters(in: .whitespacesAndNewlines)
    }

    private var canSave: Bool {
        !trimmedName.isEmpty && trimmedName.count <= Self.maximumLength && !isSaving
    }

    var body: some View {
        NavigationStack {
            Form {
                Section {
                    TextField("Recording title", text: $name, selection: $selection, axis: .vertical)
                        .lineLimit(1...6)
                        .textInputAutocapitalization(.sentences)
                        .submitLabel(.done)
                        .focused($isFocused)
                        .onChange(of: name) { previous, value in handleNewline(from: previous, to: value) }
                        .accessibilityIdentifier("recording.rename.field")
                        .listRowBackground(Theme.surface)
                } footer: {
                    Text(footer)
                        .foregroundStyle(Theme.textSecondary)
                }

                if let error {
                    Section {
                        InlineError(error)
                            .listRowBackground(Color.clear)
                    }
                }
            }
            .themedListBackground()
            .navigationTitle("Rename Recording")
            .navigationBarTitleDisplayMode(.inline)
            .toolbar {
                ToolbarItem(placement: .cancellationAction) {
                    Button("Cancel") { dismiss() }
                        .disabled(isSaving)
                }
                ToolbarItem(placement: .confirmationAction) {
                    Button {
                        Task { await save() }
                    } label: {
                        if isSaving { ProgressView() } else { Text("Save") }
                    }
                    .disabled(!canSave)
                    .accessibilityIdentifier("recording.rename.save")
                }
            }
            .interactiveDismissDisabled(isSaving)
        }
        .presentationDetents([.medium, .large])
        .task {
            isFocused = true
            // Taking focus places the cursor itself, so the end is set once it has.
            try? await Task.sleep(for: .milliseconds(150))
            selection = TextSelection(insertionPoint: name.endIndex)
        }
    }

    private var footer: String {
        if isAwaitingGeneratedTitle {
            return "Media Tools names a recording once it is transcribed. A name you save now is kept instead."
        }
        return "Use a name you will recognize in search, exports, and collections."
    }

    enum NewlineEdit: Equatable {
        case returnKey
        case paste(String)
    }

    /// A title is one line. Return, wherever the cursor is, adds exactly one newline and
    /// nothing else; any other change that brings line breaks is a paste, and they become
    /// spaces. Swift reads CRLF as one Character, so line breaks are matched by
    /// `isNewline` rather than "\n".
    static func newlineEdit(from previous: String, to value: String) -> NewlineEdit? {
        guard value.contains(where: \.isNewline) else { return nil }
        let isReturn = value.count == previous.count + 1
            && String(value.filter { !$0.isNewline }) == previous
        if isReturn { return .returnKey }
        return .paste(String(value.map { $0.isNewline ? " " : $0 }))
    }

    private func handleNewline(from previous: String, to value: String) {
        switch Self.newlineEdit(from: previous, to: value) {
        case .returnKey:
            name = previous
            Task { await save() }
        case .paste(let line):
            name = line
        case nil:
            break
        }
    }

    private func save() async {
        guard canSave else { return }
        // Saving the same name still matters while the title is being generated: it is
        // what tells the server to keep this name instead.
        guard trimmedName != currentTitle || isAwaitingGeneratedTitle else {
            dismiss()
            return
        }
        isSaving = true
        error = nil
        defer { isSaving = false }
        do {
            try await onSave(trimmedName)
            Haptics.success()
            dismiss()
        } catch {
            self.error = error.localizedDescription
            Haptics.error()
        }
    }
}
