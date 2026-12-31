import Foundation
#if os(iOS)
import UserNotifications
#else
import AppKit
#endif

/// The unread count on the app's icon: the Home Screen on iOS and iPadOS,
/// the Dock on macOS.
///
/// `FeedListViewModel` reports every change to its counts here, so the badge
/// matches the sidebar and moves at the same moments. `BadgeRefresh` updates
/// it while the app is in the background. A failed request
/// changes no counts, which leaves the last badge in place while offline.
///
/// The badge belongs to the signed-in account. `deactivate()` clears it and
/// drops later updates, such as a response from the old session landing
/// late, until the next `activate()`.
///
/// The Show Unread Badge setting hides it. The count is still kept, so that
/// turning the setting back on shows the badge at once.
@MainActor
final class UnreadBadge {
    static let shared = UnreadBadge()

    private var isActive = false
    private var count = 0
    /// When the count was last reported.
    private(set) var updatedAt = Date.distantPast
    #if os(iOS)
    /// Whether the system is known to allow the badge. Until then no count is
    /// set: the system would keep it without drawing it, then draw nothing
    /// when the same count is set after the user allows badges.
    private var isAuthorized = false
    private var isRequestingAuthorization = false
    #endif

    /// Whether the user wants a badge, whatever the system allows.
    static var isWanted: Bool {
        UserDefaults.standard.object(forKey: PreferenceKey.showsUnreadBadge) as? Bool ?? true
    }

    func activate() {
        isActive = true
    }

    func deactivate() {
        isActive = false
        count = 0
        apply()
    }

    func update(_ count: Int) {
        guard isActive else { return }
        self.count = count
        updatedAt = Date()
        show()
    }

    /// Called when the Show Unread Badge setting changes.
    func preferenceChanged() {
        show()
    }

    private func show() {
        apply()
        #if os(iOS)
        if Self.isWanted, count > 0 { requestAuthorizationIfNeeded() }
        #endif
    }

    private func apply() {
        let count = Self.isWanted ? count : 0
        #if os(iOS)
        guard isAuthorized || count == 0 else { return }
        UNUserNotificationCenter.current().setBadgeCount(count, withCompletionHandler: nil)
        #else
        NSApplication.shared.dockTile.badgeLabel = count > 0 ? String(count) : nil
        #endif
    }

    #if os(iOS)
    /// Called when the system's settings are known to allow the badge.
    func authorizationConfirmed() {
        isAuthorized = true
    }

    /// Asks for permission to show a badge, once there is a count to show.
    /// The system shows its prompt only the first time; later requests get
    /// the current answer back, including a change made in its settings.
    private func requestAuthorizationIfNeeded() {
        guard !isAuthorized, !isRequestingAuthorization else { return }
        isRequestingAuthorization = true
        Task {
            let center = UNUserNotificationCenter.current()
            // A count left from an earlier install hides the first badge in
            // the same way.
            if await center.notificationSettings().authorizationStatus == .notDetermined {
                try? await center.setBadgeCount(0)
            }
            let granted = try? await center.requestAuthorization(options: [.badge])
            isRequestingAuthorization = false
            isAuthorized = granted == true
            // The count may have changed, or the session ended, meanwhile.
            apply()
        }
    }
    #endif
}
