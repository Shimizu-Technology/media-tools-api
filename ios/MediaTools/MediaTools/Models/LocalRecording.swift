import Foundation

/// The durable, device-local state of a recording before the server accepts it.
///
/// Recording first and uploading second keeps capture independent from sign-in,
/// connectivity, and API availability. Later quick-capture intents use this same
/// model, so a lock-screen recording follows the exact same recovery path as a
/// recording started in the app.
enum LocalRecordingState: String, Codable, Sendable {
    case recording
    case ready
    case interrupted
    case invalid
    case waitingForUpload
    case uploading
    case finalizingUpload
    case serverProcessing
    case uploadFailed
}

struct LocalRecording: Identifiable, Codable, Equatable, Sendable {
    let id: UUID
    var filename: String
    let originalFilename: String?
    let createdAt: Date
    var duration: TimeInterval
    let contentType: String
    var state: LocalRecordingState
    var lastError: String?
    var uploadProgress: Double?
    var uploadObjectKey: String?
    var uploadSizeBytes: Int64?
    var uploadMimeType: String?
    var uploadTaskIdentifier: Int?
    var remoteTranscriptionID: String? = nil
    /// Account that owns this device copy. Older manifests decode this as nil and
    /// are claimed by the first signed-in account. A build before first-party
    /// sign-in may have saved a provider ID here; `migrateOwnerID` rewrites it.
    var ownerID: String? = nil
    /// Set when "Automatically transcribe" was on as this recording was saved.
    /// Older manifests decode as nil: those recordings were saved under a promise
    /// that audio is sent only on request, so they keep their manual button.
    var autoTranscribeRequested: Bool? = nil
    /// The session of an upload the share extension started. While this is set
    /// and the state is `.uploading`, the transfer is running outside this app.
    var shareUploadSessionIdentifier: String? = nil
    /// Files recorded after an interruption, in order. `filename` holds the first part.
    /// Set only until the parts are joined, and nothing may upload before then: the
    /// first part alone would look like a complete recording.
    var laterPartFilenames: [String]? = nil

    var hasUnjoinedParts: Bool { laterPartFilenames?.isEmpty == false }

    var displayTitle: String {
        if let originalFilename, !originalFilename.isEmpty {
            return (originalFilename as NSString).deletingPathExtension
        }
        return Self.titleFormatter.string(from: createdAt)
    }

    var uploadFilename: String {
        originalFilename ?? filename
    }

    var formattedDuration: String {
        let totalSeconds = max(0, Int(duration.rounded(.down)))
        let hours = totalSeconds / 3_600
        let minutes = (totalSeconds % 3_600) / 60
        let seconds = totalSeconds % 60
        if hours > 0 {
            return String(format: "%d:%02d:%02d", hours, minutes, seconds)
        }
        return String(format: "%02d:%02d", minutes, seconds)
    }

    var recoveryDescription: String {
        switch state {
        case .recording:
            return "Recording"
        case .ready:
            return "Saved on this iPhone"
        case .interrupted:
            return "Recovered after an interruption"
        case .invalid:
            return lastError ?? "Recording needs recovery"
        case .waitingForUpload:
            return lastError ?? "Waiting for a connection"
        case .uploading:
            if let lastError { return lastError }
            let percent = Int(((uploadProgress ?? 0) * 100).rounded())
            return percent > 0 ? "Uploading \(percent)%" : "Starting upload"
        case .finalizingUpload:
            return lastError ?? "Finishing securely"
        case .serverProcessing:
            return "Transcribing; device copy retained"
        case .uploadFailed:
            return lastError ?? "Upload paused"
        }
    }

    var isUploadInProgress: Bool {
        state == .waitingForUpload
            || state == .uploading
            || state == .finalizingUpload
            || state == .serverProcessing
    }

    var canUpload: Bool {
        !hasUnjoinedParts && (state == .ready || state == .interrupted || state == .uploadFailed)
    }

    /// A failed upload stays manual: it would otherwise retry a permanent
    /// rejection on every foreground. Invalid audio is never offered.
    var isWaitingForAutomaticTranscription: Bool {
        autoTranscribeRequested == true && !hasUnjoinedParts && (state == .ready || state == .interrupted)
    }

    private static let titleFormatter: DateFormatter = {
        let formatter = DateFormatter()
        formatter.dateStyle = .medium
        formatter.timeStyle = .short
        return formatter
    }()
}
