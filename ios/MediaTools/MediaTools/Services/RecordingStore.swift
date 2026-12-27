import Foundation

enum RecordingStorageCapacity {
    /// Uses Apple's important-usage value because an in-progress recording is
    /// user-created data that needs enough headroom to finish safely.
    static func available(at directoryURL: URL) -> Int64? {
        try? directoryURL.resourceValues(
            forKeys: [.volumeAvailableCapacityForImportantUsageKey]
        ).volumeAvailableCapacityForImportantUsage
    }
}

/// File-backed metadata and audio storage for recordings that have not yet been
/// accepted by the server. The JSON manifest is deliberately small and boring:
/// it is atomic, inspectable, and can be shared with system extensions through
/// an App Group in the next quick-capture phase.
struct RecordingStore {
    private struct Manifest: Codable {
        let version: Int
        var recordings: [LocalRecording]
    }

    private static let partsManifestVersion = 3

    let directoryURL: URL
    private let manifestURL: URL
    private let fileManager: FileManager

    init(rootDirectory: URL? = nil, fileManager: FileManager = .default) throws {
        self.fileManager = fileManager

        if let rootDirectory {
            directoryURL = rootDirectory
        } else {
            let applicationSupport = try fileManager.url(
                for: .applicationSupportDirectory,
                in: .userDomainMask,
                appropriateFor: nil,
                create: true
            )
            directoryURL = applicationSupport
                .appendingPathComponent("MediaTools", isDirectory: true)
                .appendingPathComponent("Recordings", isDirectory: true)
        }
        manifestURL = directoryURL.appendingPathComponent("recordings.json")

        try fileManager.createDirectory(
            at: directoryURL,
            withIntermediateDirectories: true,
            attributes: [.protectionKey: FileProtectionType.completeUntilFirstUserAuthentication]
        )
        var resourceValues = URLResourceValues()
        resourceValues.isExcludedFromBackup = true
        var mutableDirectoryURL = directoryURL
        try mutableDirectoryURL.setResourceValues(resourceValues)
    }

    func loadRecordings() throws -> [LocalRecording] {
        guard fileManager.fileExists(atPath: manifestURL.path) else { return [] }
        let data = try Data(contentsOf: manifestURL)
        let manifest = try Self.decoder.decode(Manifest.self, from: data)
        guard (1...Self.partsManifestVersion).contains(manifest.version) else {
            throw CocoaError(.coderReadCorrupt)
        }
        return manifest.recordings
            .filter(hasAnyFile)
            .sorted { $0.createdAt > $1.createdAt }
    }

    func saveRecordings(_ recordings: [LocalRecording]) throws {
        // Build 18 and earlier would ignore the later parts and send the first as the
        // whole recording. They leave a version they do not know untouched instead.
        let version = recordings.contains(where: \.hasUnjoinedParts) ? Self.partsManifestVersion : 2
        let manifest = Manifest(version: version, recordings: recordings)
        let data = try Self.encoder.encode(manifest)
        try data.write(
            to: manifestURL,
            options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication]
        )
    }

    /// Recordings that exist while the manifest cannot be read. Writing the
    /// manifest then would replace it with only what this launch knows about, and
    /// leave the earlier audio unreachable. Each recording gets its own file so one
    /// write can never cover another; the manifest absorbs them once it loads.
    func saveUnmergedRecording(_ recording: LocalRecording) throws {
        try Self.encoder.encode(recording).write(
            to: unmergedURL(for: recording.id),
            options: [.atomic, .completeFileProtectionUntilFirstUserAuthentication]
        )
    }

    func removeUnmergedRecording(id: UUID) throws {
        let url = unmergedURL(for: id)
        guard fileManager.fileExists(atPath: url.path) else { return }
        try fileManager.removeItem(at: url)
    }

    /// Throws when a file cannot be read, because a locked file may hold a
    /// recording. Undecodable content cannot improve with a retry, so it is
    /// skipped rather than keeping the manifest closed forever.
    func loadUnmergedRecordings() throws -> [LocalRecording] {
        try unmergedURLs().compactMap { url in
            let data = try Data(contentsOf: url)
            guard let recording = try? Self.decoder.decode(LocalRecording.self, from: data),
                  hasAnyFile(recording)
            else { return nil }
            return recording
        }
    }

    func removeAllUnmergedRecordings() throws {
        for url in try unmergedURLs() {
            try fileManager.removeItem(at: url)
        }
    }

    private func unmergedURL(for id: UUID) -> URL {
        directoryURL.appendingPathComponent(
            "\(Self.unmergedPrefix)\(id.uuidString.lowercased()).json",
            isDirectory: false
        )
    }

    private func unmergedURLs() throws -> [URL] {
        try fileManager.contentsOfDirectory(at: directoryURL, includingPropertiesForKeys: nil)
            .filter { $0.lastPathComponent.hasPrefix(Self.unmergedPrefix) }
    }

    private static let unmergedPrefix = "unmerged-"

    func makeRecording(
        contentType: String,
        ownerID: String? = nil,
        autoTranscribeRequested: Bool = false,
        now: Date = Date()
    ) -> LocalRecording {
        let id = UUID()
        let recording = LocalRecording(
            id: id,
            // Capture voice as linear PCM inside CAF. Unlike M4A, CAF permits
            // its final audio-data size to remain unknown and treats EOF as the
            // boundary. That makes samples written before an app termination
            // recoverable instead of depending on a final `moov` atom.
            filename: "\(id.uuidString.lowercased()).caf",
            // Keep the UUID for collision-proof device storage, but send a
            // human-readable source name to the API. The old implementation
            // exposed the private storage UUID as the recording title.
            originalFilename: "Recording — \(Self.recordingNameFormatter.string(from: now)).caf",
            createdAt: now,
            duration: 0,
            contentType: contentType,
            state: .recording,
            lastError: nil,
            uploadProgress: nil,
            uploadObjectKey: nil,
            uploadSizeBytes: nil,
            uploadMimeType: nil,
            uploadTaskIdentifier: nil,
            ownerID: ownerID,
            autoTranscribeRequested: autoTranscribeRequested
        )
        return recording
    }

    private static let recordingNameFormatter: DateFormatter = {
        let formatter = DateFormatter()
        formatter.dateStyle = .medium
        formatter.timeStyle = .short
        return formatter
    }()

    func importRecording(
        from sourceURL: URL,
        contentType: String,
        ownerID: String? = nil,
        id: UUID = UUID(),
        originalName: String? = nil,
        autoTranscribeRequested: Bool = false,
        now: Date = Date()
    ) throws -> LocalRecording {
        let sourceExtension = sourceURL.pathExtension.lowercased()
        let filename = sourceExtension.isEmpty
            ? "\(id.uuidString.lowercased()).audio"
            : "\(id.uuidString.lowercased()).\(sourceExtension)"
        let recording = LocalRecording(
            id: id,
            filename: filename,
            originalFilename: originalName ?? sourceURL.lastPathComponent,
            createdAt: now,
            duration: 0,
            contentType: contentType,
            state: .ready,
            lastError: nil,
            uploadProgress: nil,
            uploadObjectKey: nil,
            uploadSizeBytes: nil,
            uploadMimeType: nil,
            uploadTaskIdentifier: nil,
            ownerID: ownerID,
            autoTranscribeRequested: autoTranscribeRequested
        )
        // A previous process may have died after copying but before saving the
        // manifest. The inbox still owns the source, so replacing that orphan
        // is safe and makes the import retryable.
        if fileManager.fileExists(atPath: fileURL(for: recording).path) {
            try fileManager.removeItem(at: fileURL(for: recording))
        }
        try fileManager.copyItem(at: sourceURL, to: fileURL(for: recording))
        try protectRecordingFile(recording)
        return recording
    }

    func fileURL(for recording: LocalRecording) -> URL {
        directoryURL.appendingPathComponent(recording.filename, isDirectory: false)
    }

    func protectRecordingFile(_ recording: LocalRecording) throws {
        try protectFile(at: fileURL(for: recording))
    }

    func protectFile(at url: URL) throws {
        try fileManager.setAttributes(
            [.protectionKey: FileProtectionType.completeUntilFirstUserAuthentication],
            ofItemAtPath: url.path
        )
    }

    /// Every part of the recording, first to last.
    func partURLs(for recording: LocalRecording) -> [URL] {
        ([recording.filename] + (recording.laterPartFilenames ?? [])).map {
            directoryURL.appendingPathComponent($0, isDirectory: false)
        }
    }

    private func hasAnyFile(_ recording: LocalRecording) -> Bool {
        partURLs(for: recording).contains { fileManager.fileExists(atPath: $0.path) }
    }

    /// A name no file has yet, because a recorder overwrites whatever is at its URL.
    func nextPartFilename(for recording: LocalRecording) -> String {
        var number = (recording.laterPartFilenames?.count ?? 0) + 2
        while true {
            let filename = "\(Self.filePrefix(for: recording))-part-\(number).caf"
            let url = directoryURL.appendingPathComponent(filename, isDirectory: false)
            if !fileManager.fileExists(atPath: url.path) { return filename }
            number += 1
        }
    }

    /// Joins the parts into a new file and returns the recording that points to it. The
    /// parts stay on disk until the caller has saved that recording and calls
    /// `removeJoinedParts`, so a termination in between only repeats the join.
    func joinParts(of recording: LocalRecording) throws -> LocalRecording {
        guard recording.hasUnjoinedParts else { return recording }
        var joined = recording
        joined.filename = Self.joinedFilename(for: recording)
        joined.laterPartFilenames = nil
        let url = fileURL(for: joined)
        try RecordingPartJoiner.join(partURLs(for: recording), into: url)
        do {
            // The caller gives up the parts for this file, so it has to be one that uploads.
            try RecordingIntegrityValidator.validate(url: url).get()
            try protectFile(at: url)
        } catch {
            try? fileManager.removeItem(at: url)
            throw error
        }
        return joined
    }

    /// Only for a recording already saved as joined. Any other recording's parts are
    /// the only copy of its audio.
    func removeJoinedParts(of recording: LocalRecording) throws {
        guard pointsToJoinedFile(recording) else { return }
        for url in try files(of: recording) where url.lastPathComponent != recording.filename {
            try fileManager.removeItem(at: url)
        }
    }

    func pointsToJoinedFile(_ recording: LocalRecording) -> Bool {
        !recording.hasUnjoinedParts
            && recording.filename == Self.joinedFilename(for: recording)
            && fileManager.fileExists(atPath: fileURL(for: recording).path)
    }

    /// The most a join can add. It usually clones the first part for free, but a second
    /// attempt writes every part into a new file.
    func bytesNeededToJoin(_ recording: LocalRecording) -> Int64 {
        guard recording.hasUnjoinedParts else { return 0 }
        return partURLs(for: recording).reduce(0) { total, url in
            total + Int64((try? url.resourceValues(forKeys: [.fileSizeKey]).fileSize) ?? 0)
        }
    }

    /// Includes parts and a half-finished join, so no audio outlives its recording.
    ///
    /// Listed files go last, first part to newest. If this is cut short, an earlier part
    /// is missing, which keeps what is left from joining and uploading as a recording.
    func deleteFile(for recording: LocalRecording) throws {
        let listed = partURLs(for: recording)
        let listedNames = Set(listed.map(\.lastPathComponent))
        let unlisted = try files(of: recording).filter { !listedNames.contains($0.lastPathComponent) }
        for url in unlisted + listed where fileManager.fileExists(atPath: url.path) {
            try fileManager.removeItem(at: url)
        }
    }

    /// The ID is unique, so everything named after it belongs to this recording.
    private func files(of recording: LocalRecording) throws -> [URL] {
        try fileManager.contentsOfDirectory(at: directoryURL, includingPropertiesForKeys: nil)
            .filter { $0.lastPathComponent.hasPrefix(Self.filePrefix(for: recording)) }
    }

    private static func filePrefix(for recording: LocalRecording) -> String {
        recording.id.uuidString.lowercased()
    }

    private static func joinedFilename(for recording: LocalRecording) -> String {
        "\(filePrefix(for: recording))-joined.caf"
    }

    func deleteAllRecordings() throws {
        let contents = try fileManager.contentsOfDirectory(
            at: directoryURL,
            includingPropertiesForKeys: nil
        )
        for url in contents {
            try fileManager.removeItem(at: url)
        }
    }

    private static let encoder: JSONEncoder = {
        let encoder = JSONEncoder()
        encoder.dateEncodingStrategy = .iso8601
        encoder.outputFormatting = [.prettyPrinted, .sortedKeys]
        return encoder
    }()

    private static let decoder: JSONDecoder = {
        let decoder = JSONDecoder()
        decoder.dateDecodingStrategy = .iso8601
        return decoder
    }()
}
