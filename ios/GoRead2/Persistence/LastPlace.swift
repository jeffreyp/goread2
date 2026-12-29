import CoreGraphics
import Foundation

/// Where the user was in the app, kept so that a launch can return there.
///
/// iOS ends suspended apps whenever it needs the memory, so coming back to
/// the app is often a launch. This makes one look like the other: the same
/// tab or sidebar row, filter, list position, and open article, at the same
/// point in its text. `LaunchCache` supplies the articles, and stores this
/// file beside them, so it goes when the session ends.
///
/// Each part is handed out once, to the first screen that asks for it. A list
/// opened later in the session starts from its top, as usual.
@MainActor
final class LastPlace {
    static let shared = LastPlace(cache: .shared)

    /// After this long away, a launch starts at the top of the unread
    /// articles instead: by then the user is back for what is new.
    static let maxAge: TimeInterval = 8 * 60 * 60

    struct ListPlace: Codable {
        var unreadOnly: Bool?
        /// The article in the reader, if it was open.
        var openArticleID: Int?
        /// The first row on screen.
        var topArticleID: Int?
    }

    struct Place: Codable {
        var savedAt = Date.distantPast
        /// The iPhone's tab.
        var tab: String?
        /// The iPad and Mac sidebar's row, or the feed open in the iPhone's
        /// Feeds tab, as `FeedSelection.apiFeedID`.
        var list: String?
        /// Nil while the sidebar follows the system's choice for the screen.
        var isSidebarShown: Bool?
        /// By `FeedSelection.apiFeedID`.
        var lists: [String: ListPlace] = [:]
        /// How far the open article is scrolled.
        var readerArticleID: Int?
        var readerOffset: CGFloat?
        /// True when that is neither near the start nor near the end.
        var isPartwayRead: Bool?
    }

    private let cache: LaunchCache
    private var current = Place()
    /// What is left of the last session's place for the screens to take.
    private var restorable: Place?
    /// When the user last scrolled the list or the reader.
    private(set) var touchedAt = Date.distantPast

    private init(cache: LaunchCache) {
        self.cache = cache
    }

    /// Reads the last session's place. Called once, before the first screen
    /// is built.
    func restore() {
        guard let place = cache.loadPlace(),
              Date().timeIntervalSince(place.savedAt) < Self.maxAge else { return }
        restorable = place
        current = place
    }

    /// Forgets the place when the session ends.
    func reset() {
        current = Place()
        restorable = nil
    }

    /// Writes the place to disk. Called whenever the app leaves the
    /// foreground, and on each change that moves the user to another screen.
    func save() {
        current.savedAt = Date()
        cache.savePlace(current)
    }

    // MARK: - Restoring

    /// When the last session's place was saved, if this launch returns to it.
    var restoredAt: Date? { restorable?.savedAt }

    var restoredTab: String? { restorable?.tab }

    var restoredSidebarShown: Bool? { restorable?.isSidebarShown }

    /// The feed or sidebar row that was open.
    var restoredList: String? { restorable?.list }

    func takeList(_ list: String) -> ListPlace? {
        restorable?.lists.removeValue(forKey: list)
    }

    /// Drops every list's place but one: on iPad and Mac only the selected
    /// list was on screen.
    func restoreOnly(_ list: String?) {
        guard let place = restorable else { return }
        restorable?.lists = place.lists.filter { $0.key == list }
        current.lists = current.lists.filter { $0.key == list }
    }

    func takeReaderOffset(articleID: Int) -> CGFloat? {
        guard restorable?.readerArticleID == articleID else { return nil }
        defer { restorable?.readerOffset = nil }
        return restorable?.readerOffset
    }

    /// The article list the launch opens on, for `NetworkClient` to ask for
    /// ahead of the screens. Nil when it opens on something else.
    var launchList: (list: String, unreadOnly: Bool)? {
        let list: String?
        switch current.tab {
        case nil: list = current.list ?? FeedSelection.all.apiFeedID
        case "today": list = FeedSelection.all.apiFeedID
        case "feeds": list = current.list
        default: list = nil
        }
        guard let list, list == FeedSelection.all.apiFeedID || Int(list) != nil else { return nil }
        return (list, current.lists[list]?.unreadOnly ?? (list == FeedSelection.all.apiFeedID))
    }

    // MARK: - Recording

    /// The feed or sidebar row open now.
    var openList: String? { current.list }

    func setTab(_ tab: String) {
        guard current.tab != tab else { return }
        current.tab = tab
        save()
    }

    /// Records the open feed or sidebar row, and forgets the one before.
    func setList(_ list: String?) {
        guard current.list != list else { return }
        if let previous = current.list, Int(previous) != nil { current.lists[previous] = nil }
        current.list = list
        save()
    }

    func setSidebarShown(_ isShown: Bool?) {
        guard current.isSidebarShown != isShown else { return }
        current.isSidebarShown = isShown
        save()
    }

    func setUnreadOnly(_ unreadOnly: Bool, in list: String) {
        current.lists[list, default: ListPlace()].unreadOnly = unreadOnly
        save()
    }

    func setOpenArticle(_ id: Int?, in list: String) {
        guard current.lists[list]?.openArticleID != id else { return }
        current.lists[list, default: ListPlace()].openArticleID = id
        save()
    }

    /// Changes as the list scrolls, so it is not written until `save()`.
    func setTopArticle(_ id: Int, in list: String) {
        current.lists[list, default: ListPlace()].topArticleID = id
    }

    /// Not written until `save()`, like the list's position.
    func setReaderOffset(_ offset: CGFloat, isPartway: Bool, articleID: Int) {
        current.readerArticleID = articleID
        current.readerOffset = offset
        current.isPartwayRead = isPartway
    }

    /// True when the app was last left in the middle of this article.
    func isPartwayThrough(articleID: Int?) -> Bool {
        current.readerArticleID == articleID && current.isPartwayRead == true
    }

    func noteTouch() {
        touchedAt = Date()
    }
}
