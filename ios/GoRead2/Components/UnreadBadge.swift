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
@MainActor
final class UnreadBadge {
    static let shared = UnreadBadge()

    private var isActive = false
    private var count = 0
    /// When the count was last reported.
    private(set) var updatedAt = Date.distantPast
    #if os(iOS)
    private var hasRequestedAuthorization = false
    #endif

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
        apply()
        #if os(iOS)
        if count > 0 { requestAuthorizationIfNeeded() }
        #endif
    }

    private func apply() {
        #if os(iOS)
        // Fails without permission, which leaves the icon plain.
        UNUserNotificationCenter.current().setBadgeCount(count, withCompletionHandler: nil)
        #else
        NSApplication.shared.dockTile.badgeLabel = count > 0 ? String(count) : nil
        #endif
    }

    #if os(iOS)
    /// Asks for permission to show a badge, once there is a count to show.
    /// The system shows its prompt only the first time; later launches get
    /// the earlier answer back.
    private func requestAuthorizationIfNeeded() {
        guard !hasRequestedAuthorization else { return }
        hasRequestedAuthorization = true
        Task {
            let granted = try? await UNUserNotificationCenter.current().requestAuthorization(options: [.badge])
            // The count may have changed, or the session ended, meanwhile.
            if granted == true { apply() }
        }
    }
    #endif
}
