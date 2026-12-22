import Foundation

/// Which articles a list shows: a single feed, the merged "All Articles"
/// stream, the user's starred articles, or a title search.
enum FeedSelection: Hashable {
    case all
    case feed(Feed)
    case starred
    case search

    var title: String {
        switch self {
        case .all:
            return "All Articles"
        case .feed(let feed):
            return feed.title
        case .starred:
            return "Starred"
        case .search:
            return "Search"
        }
    }

    /// Path component for /api/feeds/:id/articles, and the name lists are
    /// cached under. The backend addresses the merged stream as feed "all".
    var apiFeedID: String {
        switch self {
        case .all:
            return "all"
        case .feed(let feed):
            return String(feed.id)
        case .starred:
            return "starred"
        case .search:
            return "search"
        }
    }

    /// True for the lists that new articles arrive in. They have an unread
    /// filter and are read from top to bottom; Starred and Search
    /// are for finding articles again.
    var isStream: Bool {
        switch self {
        case .all, .feed:
            return true
        case .starred, .search:
            return false
        }
    }
}
