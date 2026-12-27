import AudioToolbox
import Foundation

enum RecordingPartJoinerError: Error, Equatable {
    case noAudio
    case missingPart
    case unreadablePart
    case differentFormat
    case couldNotWrite
}

/// Puts the parts of an interrupted recording into one file.
///
/// The parts are never changed. The first is copied, which APFS does without using more
/// space or time, and the rest are appended to that copy. A part that holds audio but
/// cannot be read fails the whole join, so audio is never left out silently.
enum RecordingPartJoiner {
    /// A recorder that captured nothing leaves only its header, padded to this size.
    private static let emptyFileLimit = 4_096
    private static let copyBufferSize: UInt32 = 1_024 * 1_024

    static func join(_ parts: [URL], into destination: URL) throws {
        // The app can be terminated after the newest part is listed and before its file
        // exists. Any other missing file held audio.
        guard parts.dropLast().allSatisfy({ FileManager.default.fileExists(atPath: $0.path) }) else {
            throw RecordingPartJoinerError.missingPart
        }
        let parts = try parts.filter { try audioByteCount(of: $0) > 0 }
        guard let first = parts.first else { throw RecordingPartJoinerError.noAudio }

        do {
            try write(parts, to: destination) {
                try FileManager.default.copyItem(at: first, to: destination)
                return (try open(destination, .readWritePermission), Array(parts.dropFirst()))
            }
        } catch {
            // Core Audio cannot extend a file whose recorder never finished it, but can
            // still read it. A new file made from every part does not depend on that.
            try write(parts, to: destination) {
                (try createFile(at: destination, like: first), parts)
            }
        }
    }

    /// `start` opens the new file and returns the parts still to append. Either every
    /// byte arrives or no file is left behind.
    private static func write(
        _ parts: [URL],
        to destination: URL,
        start: () throws -> (AudioFileID, [URL])
    ) throws {
        let fileManager = FileManager.default
        if fileManager.fileExists(atPath: destination.path) {
            try fileManager.removeItem(at: destination)
        }
        do {
            let (output, remaining) = try start()
            try closing(output) { output in
                for part in remaining {
                    try append(part, to: output)
                }
            }
            let expected = try parts.reduce(Int64(0)) { try $0 + audioByteCount(of: $1) }
            guard try audioByteCount(of: destination) == expected else {
                throw RecordingPartJoinerError.couldNotWrite
            }
        } catch {
            try? fileManager.removeItem(at: destination)
            throw error
        }
    }

    /// Whole frames only: a termination can cut the last one short.
    static func audioByteCount(of url: URL) throws -> Int64 {
        let size = try? url.resourceValues(forKeys: [.fileSizeKey]).fileSize
        guard FileManager.default.fileExists(atPath: url.path) else { return 0 }
        do {
            return try closing(open(url, .readPermission)) { try wholeFrameByteCount($0) }
        } catch {
            if let size, size <= emptyFileLimit { return 0 }
            throw error
        }
    }

    private static func append(_ part: URL, to output: AudioFileID) throws {
        try closing(open(part, .readPermission)) { source in
            let format = try dataFormat(source)
            let outputFormat = try dataFormat(output)
            guard format.mFormatID == outputFormat.mFormatID,
                  format.mFormatFlags == outputFormat.mFormatFlags,
                  format.mSampleRate == outputFormat.mSampleRate,
                  format.mChannelsPerFrame == outputFormat.mChannelsPerFrame,
                  format.mBytesPerFrame == outputFormat.mBytesPerFrame
            else { throw RecordingPartJoinerError.differentFormat }

            let total = try wholeFrameByteCount(source)
            var writeOffset = try wholeFrameByteCount(output)
            var readOffset: Int64 = 0
            let buffer = UnsafeMutableRawPointer.allocate(
                byteCount: Int(copyBufferSize), alignment: 16
            )
            defer { buffer.deallocate() }

            while readOffset < total {
                var count = UInt32(min(Int64(copyBufferSize), total - readOffset))
                let status = AudioFileReadBytes(source, false, readOffset, &count, buffer)
                guard status == noErr || status == kAudioFileEndOfFileError, count > 0 else {
                    throw RecordingPartJoinerError.unreadablePart
                }
                var written = count
                guard AudioFileWriteBytes(output, false, writeOffset, &written, buffer) == noErr,
                      written == count
                else { throw RecordingPartJoinerError.couldNotWrite }
                readOffset += Int64(count)
                writeOffset += Int64(count)
            }
        }
    }

    private static func open(_ url: URL, _ permissions: AudioFilePermissions) throws -> AudioFileID {
        var file: AudioFileID?
        guard AudioFileOpenURL(url as CFURL, permissions, 0, &file) == noErr, let file else {
            throw RecordingPartJoinerError.unreadablePart
        }
        return file
    }

    private static func createFile(at destination: URL, like part: URL) throws -> AudioFileID {
        var format = try closing(open(part, .readPermission)) { try dataFormat($0) }
        var file: AudioFileID?
        guard AudioFileCreateWithURL(
            destination as CFURL, kAudioFileCAFType, &format, .eraseFile, &file
        ) == noErr, let file else { throw RecordingPartJoinerError.couldNotWrite }
        return file
    }

    private static func closing<Result>(
        _ file: AudioFileID,
        _ body: (AudioFileID) throws -> Result
    ) throws -> Result {
        let result: Result
        do {
            result = try body(file)
        } catch {
            AudioFileClose(file)
            throw error
        }
        // Closing writes the final length, so a failure here means the file is not whole.
        guard AudioFileClose(file) == noErr else { throw RecordingPartJoinerError.couldNotWrite }
        return result
    }

    private static func wholeFrameByteCount(_ file: AudioFileID) throws -> Int64 {
        var count: UInt64 = 0
        var size = UInt32(MemoryLayout<UInt64>.size)
        guard AudioFileGetProperty(file, kAudioFilePropertyAudioDataByteCount, &size, &count) == noErr else {
            throw RecordingPartJoinerError.unreadablePart
        }
        let frameSize = UInt64(max(1, try dataFormat(file).mBytesPerFrame))
        guard let wholeFrames = Int64(exactly: count - count % frameSize) else {
            throw RecordingPartJoinerError.unreadablePart
        }
        return wholeFrames
    }

    private static func dataFormat(_ file: AudioFileID) throws -> AudioStreamBasicDescription {
        var format = AudioStreamBasicDescription()
        var size = UInt32(MemoryLayout<AudioStreamBasicDescription>.size)
        guard AudioFileGetProperty(file, kAudioFilePropertyDataFormat, &size, &format) == noErr else {
            throw RecordingPartJoinerError.unreadablePart
        }
        return format
    }
}
