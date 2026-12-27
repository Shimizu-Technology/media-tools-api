import AVFoundation
import Foundation

/// Records one part of a recording.
///
/// `AVAudioRecorder` finishes and closes its file when a call, Siri, or an alarm takes
/// the microphone. Calling `record()` on a finished recorder starts the same file again
/// and erases what it held, so a finished recorder is never reused: capture continues in
/// a new part with a new recorder.
@MainActor
protocol RecordingPartRecorder: AnyObject {
    /// Zero once the recorder has finished.
    var currentTime: TimeInterval { get }
    var isRecording: Bool { get }
    func record() -> Bool
    func pause()
    func stop()
    func updateMeters()
    func averagePower(forChannel channelNumber: Int) -> Float
}

extension AVAudioRecorder: RecordingPartRecorder {
    // Linear PCM in CAF remains structurally recoverable if iOS terminates the app
    // before stop() can run. 16 kHz mono is the speech model's target bandwidth and uses
    // about 115 MB per hour before the server normalizes to MP3.
    static let partSettings: [String: Any] = [
        AVFormatIDKey: Int(kAudioFormatLinearPCM),
        AVSampleRateKey: 16_000.0,
        AVNumberOfChannelsKey: 1,
        AVLinearPCMBitDepthKey: 16,
        AVLinearPCMIsFloatKey: false,
        AVLinearPCMIsBigEndianKey: false,
        AVLinearPCMIsNonInterleaved: false,
    ]

    static func forPart(at url: URL) throws -> AVAudioRecorder {
        let recorder = try AVAudioRecorder(url: url, settings: partSettings)
        recorder.isMeteringEnabled = true
        return recorder
    }
}

#if DEBUG
/// Stands in for the microphone in unit and UI tests. It keeps the parts of
/// `AVAudioRecorder`'s behavior that can lose audio: an interruption finishes the file,
/// and `record()` on a finished recorder starts that file over.
@MainActor
final class SimulatedPartRecorder: RecordingPartRecorder {
    private let url: URL
    private var recordedBeforePause: TimeInterval = 0
    private var runningSince: Date?
    private var hasStarted = false
    private nonisolated(unsafe) var interruptionObserver: NSObjectProtocol?

    init(url: URL) {
        self.url = url
        interruptionObserver = NotificationCenter.default.addObserver(
            forName: AVAudioSession.interruptionNotification,
            object: nil,
            queue: nil
        ) { [weak self] notification in
            guard notification.userInfo?[AVAudioSessionInterruptionTypeKey] as? UInt
                == AVAudioSession.InterruptionType.began.rawValue else { return }
            // Tests post on the main thread and need this before the app's own handler.
            // The system can post on another.
            if Thread.isMainThread {
                MainActor.assumeIsolated { self?.finishIfRunning() }
            } else {
                Task { @MainActor [weak self] in self?.finishIfRunning() }
            }
        }
    }

    deinit {
        if let interruptionObserver {
            NotificationCenter.default.removeObserver(interruptionObserver)
        }
    }

    /// A paused recorder survives an interruption; a running one finishes.
    private func finishIfRunning() {
        if isRecording { stop() }
    }

    var isRecording: Bool { runningSince != nil }

    var currentTime: TimeInterval {
        recordedBeforePause + (runningSince.map { Date().timeIntervalSince($0) } ?? 0)
    }

    /// A call still holding the microphone.
    static var refusesToRecord = false

    func record() -> Bool {
        guard !Self.refusesToRecord else { return false }
        if !hasStarted {
            guard write(seconds: 0) else { return false }
            hasStarted = true
        }
        runningSince = Date()
        return true
    }

    func pause() {
        recordedBeforePause = currentTime
        runningSince = nil
        _ = write(seconds: recordedBeforePause)
    }

    func stop() {
        guard hasStarted else { return }
        pause()
        recordedBeforePause = 0
        hasStarted = false
    }

    func updateMeters() {}

    /// A believable speech envelope.
    func averagePower(forChannel channelNumber: Int) -> Float {
        let level = 0.02 + 0.3 * abs(sin(currentTime * 4.3) * cos(currentTime * 1.7))
        return Float(20 * log10(level))
    }

    private func write(seconds: TimeInterval) -> Bool {
        let samples = max(1, Int(seconds * 16_000))
        return (try? SimulatedCAF.data(samples: samples).write(to: url)) != nil
    }
}

/// A playable 16 kHz mono CAF, in the format the app records.
enum SimulatedCAF {
    static func data(samples: Int, value: Int16 = 0, dataSizeIsUnknown: Bool = false) -> Data {
        var file = Data()
        func append<T: FixedWidthInteger>(_ value: T) {
            withUnsafeBytes(of: value.bigEndian) { file.append(contentsOf: $0) }
        }
        file.append(contentsOf: Array("caff".utf8))
        append(UInt16(1))
        append(UInt16(0))

        file.append(contentsOf: Array("desc".utf8))
        append(Int64(32))
        append(Float64(16_000).bitPattern)
        file.append(contentsOf: Array("lpcm".utf8))
        append(UInt32(2)) // little endian
        append(UInt32(2)) // bytes per packet
        append(UInt32(1)) // frames per packet
        append(UInt32(1)) // channels
        append(UInt32(16)) // bits per channel

        // The data chunk opens with a four-byte edit count. A size of -1 is what a
        // recorder leaves when the app is terminated before it can finish.
        file.append(contentsOf: Array("data".utf8))
        append(dataSizeIsUnknown ? Int64(-1) : Int64(samples * 2 + 4))
        append(UInt32(0))
        let audio = [Int16](repeating: value.littleEndian, count: samples)
        audio.withUnsafeBytes { file.append(contentsOf: $0) }
        return file
    }
}
#endif
