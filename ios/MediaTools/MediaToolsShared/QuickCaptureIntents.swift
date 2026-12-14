import AppIntents
import Foundation

/// The single action Leon can map to the iPhone Action Button or Back Tap.
/// A second invocation stops the current recording, matching a physical toggle.
/// LiveActivityIntent guarantees that iOS runs the implementation in the host
/// app process instead of the short-lived WidgetKit extension process.
struct QuickRecordIntent: AudioRecordingIntent, LiveActivityIntent {
    static let title: LocalizedStringResource = "Quick Record"
    static let description = IntentDescription(
        "Open Media Tools and start a private voice recording, or stop and save the recording already in progress."
    )

    // iOS deliberately blocks a general-purpose microphone session from being
    // activated by a cold, background-only process. Foregrounding first keeps
    // the Action Button a one-press workflow while satisfying that privacy
    // boundary; capture continues normally after the phone locks or the person
    // switches apps.
    static let openAppWhenRun = true

    // IntentModes was introduced with the iOS 26 SDK. Keep Xcode 16 / iOS 18
    // builders on openAppWhenRun while newer SDKs express the same foreground
    // requirement through the replacement API.
    #if compiler(>=6.2)
    @available(iOS 26.0, *)
    static var supportedModes: IntentModes { [.foreground(.immediate)] }
    #endif

    @MainActor
    func perform() async throws -> some IntentResult {
        #if WIDGET_EXTENSION
        // The system executes LiveActivityIntent in the app process. This body
        // only lets the widget extension compile and expose intent metadata.
        return .result()
        #else
        // A stop saved in this process should start its upload straight away,
        // which needs the upload coordinator to exist and be listening.
        _ = RecordingUploadCoordinator.shared
        _ = await RecordingCoordinator.shared.toggleFromSystem()
        QuickCaptureNavigation.requestRecordTab()
        return .result()
        #endif
    }
}

/// Used by the Live Activity's explicit Stop button. Keeping this separate from
/// the toggle prevents a delayed double tap from accidentally starting another
/// recording after the first one has stopped.
struct StopRecordingIntent: LiveActivityIntent {
    static let title: LocalizedStringResource = "Stop Recording"
    static let description = IntentDescription("Stop and safely save the active Media Tools recording.")

    @MainActor
    func perform() async throws -> some IntentResult {
        #if WIDGET_EXTENSION
        return .result()
        #else
        _ = RecordingUploadCoordinator.shared
        _ = await RecordingCoordinator.shared.stopFromSystem()
        return .result()
        #endif
    }
}

struct PauseRecordingIntent: LiveActivityIntent {
    static let title: LocalizedStringResource = "Pause Recording"
    static let description = IntentDescription(
        "Pause the active Media Tools recording without ending it."
    )

    @MainActor
    func perform() async throws -> some IntentResult {
        #if WIDGET_EXTENSION
        return .result()
        #else
        _ = RecordingCoordinator.shared.pause()
        return .result()
        #endif
    }
}

struct ResumeRecordingIntent: LiveActivityIntent {
    static let title: LocalizedStringResource = "Resume Recording"
    static let description = IntentDescription("Resume the paused Media Tools recording.")

    @MainActor
    func perform() async throws -> some IntentResult {
        #if WIDGET_EXTENSION
        return .result()
        #else
        _ = RecordingCoordinator.shared.resume()
        return .result()
        #endif
    }
}

/// The Live Activity's Resume for a recording a call left waiting. iOS may refuse the
/// microphone to an app in the background after a call, so this one brings the app
/// forward before resuming, like Quick Record. It resumes here rather than through a
/// link, which only the signed-in app handles, so signed-out Quick Capture can continue.
struct ResumeAfterInterruptionIntent: LiveActivityIntent {
    static let title: LocalizedStringResource = "Resume Recording After a Call"
    static let description = IntentDescription("Open Media Tools and resume the recording a call paused.")
    static let openAppWhenRun = true

    #if compiler(>=6.2)
    @available(iOS 26.0, *)
    static var supportedModes: IntentModes { [.foreground(.immediate)] }
    #endif

    @MainActor
    func perform() async throws -> some IntentResult {
        #if WIDGET_EXTENSION
        return .result()
        #else
        // A refusal shows on the recorder, which signed in is brought forward too.
        _ = RecordingCoordinator.shared.resume()
        QuickCaptureNavigation.requestRecordTab()
        return .result()
        #endif
    }
}

extension Notification.Name {
    static let mediaToolsQuickCapture = Notification.Name("MediaToolsQuickCapture")
}

/// The notification handles warm launches. The persisted one-shot flag covers
/// cold launches where the intent can finish before MainView subscribes.
enum QuickCaptureNavigation {
    private static let recordTabRequestKey = "MediaToolsQuickCaptureRequestedRecordTab"

    @MainActor
    static func requestRecordTab() {
        UserDefaults.standard.set(true, forKey: recordTabRequestKey)
        NotificationCenter.default.post(name: .mediaToolsQuickCapture, object: nil)
    }

    @MainActor
    static func consumeRecordTabRequest() -> Bool {
        guard UserDefaults.standard.bool(forKey: recordTabRequestKey) else { return false }
        UserDefaults.standard.removeObject(forKey: recordTabRequestKey)
        return true
    }
}

struct MediaToolsAppShortcuts: AppShortcutsProvider {
    static var appShortcuts: [AppShortcut] {
        AppShortcut(
            intent: QuickRecordIntent(),
            phrases: [
                "Quick record with \(.applicationName)",
                "Start recording with \(.applicationName)",
                "Toggle \(.applicationName) recording",
            ],
            shortTitle: "Quick Record",
            systemImageName: "mic.fill"
        )

        AppShortcut(
            intent: StopRecordingIntent(),
            phrases: [
                "Stop recording with \(.applicationName)",
                "Save my \(.applicationName) recording",
            ],
            shortTitle: "Stop Recording",
            systemImageName: "stop.circle.fill"
        )

        AppShortcut(
            intent: PauseRecordingIntent(),
            phrases: [
                "Pause my \(.applicationName) recording",
            ],
            shortTitle: "Pause Recording",
            systemImageName: "pause.circle.fill"
        )

        AppShortcut(
            intent: ResumeRecordingIntent(),
            phrases: [
                "Resume my \(.applicationName) recording",
            ],
            shortTitle: "Resume Recording",
            systemImageName: "play.circle.fill"
        )
    }
}
