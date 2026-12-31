import Foundation
#if os(iOS)
import BackgroundTasks
import UserNotifications
#endif

/// Keeps the unread badge current while the app is in the background.
///
/// On iOS and iPadOS the system wakes the app when it sees fit, no sooner
/// than `interval` after the app was last open. On macOS a background
/// activity does the same while the app is running.
///
/// The server fetches feeds every two hours, so checking more often would
/// find little. Counting is also its most expensive query, so checks are
/// skipped when the count is recent or there is no badge to show.
@MainActor
enum BadgeRefresh {
    /// Posted with the new counts, `[Int: Int]` by feed ID, as the object, so
    /// that an open feed list shows the same number as the badge.
    static let didFetch = Notification.Name("BadgeRefresh.didFetch")

    private static let interval: TimeInterval = 2 * 60 * 60

    /// Fetches the counts and updates the badge. A failure leaves the badge
    /// as it is.
    private static func run() async {
        let client = NetworkClient.shared
        guard let credential = client.credential else { return }
        do {
            let counts = try await client.getUnreadCounts()
            // The session may have ended or changed meanwhile.
            guard client.credential == credential else { return }
            NotificationCenter.default.post(name: didFetch, object: counts)
            // Waking the app does not open a screen, so the session may not
            // have been restored.
            UnreadBadge.shared.activate()
            UnreadBadge.shared.update(counts.values.reduce(0, +))
        } catch NetworkError.unauthorized {
            // The app signs out when it is next opened.
            if client.credential == credential { UnreadBadge.shared.deactivate() }
        } catch {}
    }

    #if os(iOS)
    /// Also listed in Info.plist under BGTaskSchedulerPermittedIdentifiers.
    static let taskIdentifier = "org.jeffreypratt.goread2.badge-refresh"

    /// Asks the system for the next wake-up, replacing any earlier request.
    static func schedule() {
        guard UnreadBadge.isWanted, NetworkClient.shared.credential != nil else { return }
        let request = BGAppRefreshTaskRequest(identifier: taskIdentifier)
        request.earliestBeginDate = Date(timeIntervalSinceNow: interval)
        // Fails when the user has turned off Background App Refresh.
        try? BGTaskScheduler.shared.submit(request)
    }

    static func handleTask() async {
        // Turned off after this wake-up was requested.
        guard UnreadBadge.isWanted else { return }
        let settings = await UNUserNotificationCenter.current().notificationSettings()
        // Opening the app schedules again, in case badges are turned on.
        guard settings.badgeSetting == .enabled else { return }
        // Asking later could outlast the time the system gives this task.
        UnreadBadge.shared.authorizationConfirmed()
        schedule()
        await run()
    }
    #else
    private static let activity = NSBackgroundActivityScheduler(identifier: "org.jeffreypratt.goread2.badge-refresh")

    /// Starts the checks, which last until the app quits.
    static func start() {
        activity.repeats = true
        // How often to look at the count's age, not to fetch it.
        activity.interval = 30 * 60
        activity.schedule { completion in
            Task { @MainActor in
                if UnreadBadge.isWanted,
                   Date().timeIntervalSince(UnreadBadge.shared.updatedAt) >= interval { await run() }
                completion(.finished)
            }
        }
    }
    #endif
}
