import Combine
import Foundation

/// State for the article list screen: one page-at-a-time cursor pagination
/// over /api/feeds/:id/articles, the starred articles, or a title search; an
/// unread-only filter; and optimistic mark-read on opening an article.
///
/// Every list except a search starts from its first pages in `LaunchCache` when
/// there are any, for its feed and filter, and writes them back on every
/// change. A list that a launch reopens where the user left it (`LastPlace`)
/// keeps its cached articles and only checks them against the server; any
/// other is replaced by the server's list. Without a connection the cached page stays on screen with the
/// time it was fetched, actions that need the server are disabled, and the
/// reader shows the content of articles it has fetched before.
@MainActor
final class ArticleListViewModel: ObservableObject {
    /// Sentinel article ID for the position one past the last article, where
    /// the reader shows the end-of-list page instead of an article. Real
    /// article IDs from the server are positive.
    static let endOfListID = -1

    @Published private(set) var articles: [Article] = [] {
        didSet { saveToCache() }
    }
    /// True once the first load from the server has completed, successfully
    /// or not.
    @Published private(set) var hasLoaded = false
    /// True while the list shows a first page from the cache: the server
    /// has not answered yet, or the load failed.
    @Published private(set) var isShowingCachedData = false
    /// When the server returned the first page on screen, or nil before any
    /// load and for a cached page written before the date was kept.
    @Published private(set) var fetchedAt: Date?
    /// True when the latest load failed, so an empty list is a failure to
    /// reach the server rather than a feed with no articles.
    @Published private(set) var loadFailed = false
    /// True after a request failed for lack of a connection, until a later
    /// one succeeds or the device's network path returns.
    @Published private(set) var lostConnection = false
    @Published private(set) var isLoadingMore = false
    /// True after an unread-only page came back empty. The server skips read
    /// articles a stretch at a time, so more empty pages usually follow, back
    /// through months of them. The list and the reader stop there and offer
    /// `lookForOlder()` instead.
    @Published private(set) var isPagingPaused = false
    @Published private(set) var isLookingForOlder = false
    /// A newer first page found by `checkForNewArticles()`, held until the
    /// user asks for it so the list does not change under them.
    @Published private var pendingPage: PaginatedArticles?
    /// The article the end-of-list page follows: the one the reader moved
    /// forward from to reach it. Pages loaded after that move put further
    /// articles after it, and the reader continues into them.
    @Published private(set) var endOfListAnchorID: Int?
    /// True while the end-of-list page looks for further articles in the
    /// background, which the reader shows instead of waiting on it.
    @Published private(set) var isSearchingForMore = false
    /// The All Articles stream opens unread-only, since its common use is
    /// catching up; per-feed lists open showing everything.
    @Published private(set) var unreadOnly: Bool
    /// What the user has typed in the search field.
    @Published var searchText = ""
    /// The query the list shows results for, empty before a search.
    @Published private(set) var searchQuery = ""
    @Published var errorMessage: String?
    /// Articles whose full content could not be fetched (or is genuinely
    /// empty); the reader falls back to the description for these instead of
    /// showing a loading placeholder forever.
    @Published private(set) var contentUnavailable: Set<Int> = []

    /// Called when the API reports 401: the session is gone server-side and
    /// the app should return to the login screen.
    var onSessionExpired: () -> Void = {}
    /// Called with an article's feed ID and the change to that feed's unread
    /// count (-1 when marked read, +1 when marked unread, and the reverse
    /// when a failed request is rolled back). The split view uses it to keep
    /// the sidebar's badges current without refetching every count.
    var onUnreadCountChange: (_ feedID: Int, _ delta: Int) -> Void = { _, _ in }

    /// Server-side unread counts include only articles published within this
    /// window (unreadCountWindowDays in the Go database layer), so read-state
    /// changes on older articles leave the counts alone.
    private static let unreadCountWindow: TimeInterval = 90 * 24 * 60 * 60

    /// A read or star change made in one list, for the others on screen to
    /// copy: on iPhone, the Today tab and a list open under Feeds can hold
    /// the same article.
    private struct StateChange {
        enum Kind {
            case article(Article)
            case allRead
        }

        let source: ObjectIdentifier
        let kind: Kind
    }

    private static let stateChanges = PassthroughSubject<StateChange, Never>()
    private var stateChangeObserver: AnyCancellable?

    let selection: FeedSelection
    private let client: NetworkClient
    private let launchCache: LaunchCache
    private let connectivity: ConnectivityMonitor
    private var connectivityObserver: AnyCancellable?
    /// Where the next page starts, or nil after the last one.
    private(set) var nextCursor: String?
    /// The number of leading `articles` that the cache holds, and the cursor
    /// that follows them: the first page, and later ones up to
    /// `cachedArticleLimit`, so that a launch can return to a place further
    /// down the list.
    private var firstPageCount = 0
    private var firstPageCursor: String?
    private static let cachedArticleLimit = 200
    /// The place this launch returns to, until the list has appeared.
    private var restoredPlace: LastPlace.ListPlace?
    /// True until the first check of a list reopened where the user left it.
    private var keepsPlace = false
    /// The article reopened by this launch, until the reader has shown it.
    private var reopenedArticleID: Int?
    /// The rows on screen. Not published: nothing is drawn from it.
    private var visibleIDs: Set<Int> = []
    /// Articles whose state was changed here while a page was on its way,
    /// which that page may not know about yet.
    private var changedDuringFetch: Set<Int> = []
    /// Off while the initializer fills in the cached page, which needs no
    /// writing back.
    private var savesToCache = false
    /// The next-page fetch in flight, shared so a second caller waits for it
    /// instead of returning early.
    private var loadMoreTask: Task<Bool, Never>?
    /// The end-of-list page's background search, while it runs.
    private var searchTask: Task<Void, Never>?
    /// The least time between a load or check and the next check for new
    /// articles.
    static let newArticleCheckInterval: TimeInterval = 15 * 60
    /// The number of articles the server returns at a time.
    static let pageSize = 50
    private var checkedForNewAt: Date?
    private var isCheckingForNew = false
    private var isLoadingFirst = false
    /// Articles the user marked unread, which scrolling past leaves alone.
    private var keptUnread: Set<Int> = []
    /// Full-content fetches currently in flight, keyed by article ID.
    private var contentFetches: Set<Int> = []
    /// Articles in `contentUnavailable` only because the fetch found no
    /// connection; they are fetched again once one returns.
    private var contentMissingOffline: Set<Int> = []

    init(selection: FeedSelection,
         client: NetworkClient = .shared,
         launchCache: LaunchCache? = nil,
         connectivity: ConnectivityMonitor? = nil) {
        self.selection = selection
        self.client = client
        // A default argument cannot reach the main actor's shared instances.
        self.launchCache = launchCache ?? .shared
        self.connectivity = connectivity ?? .shared
        if case .all = selection {
            unreadOnly = true
        } else {
            unreadOnly = false
        }
        if let place = LastPlace.shared.takeList(selection.apiFeedID) {
            if selection.isStream, let filter = place.unreadOnly { unreadOnly = filter }
            restoredPlace = place
            keepsPlace = selection.isStream
        }
        restoreFromCache()
        reopenArticle()
        savesToCache = true
        connectivityObserver = self.connectivity.$isOffline
            .removeDuplicates()
            .dropFirst()
            .sink { [weak self] isOffline in
                self?.connectivityChanged(isOffline: isOffline)
            }
        stateChangeObserver = Self.stateChanges.sink { [weak self] change in
            self?.apply(change)
        }
    }

    /// Copies a change made in another list, which has already sent it to
    /// the server and adjusted the unread counts.
    private func apply(_ change: StateChange) {
        guard change.source != ObjectIdentifier(self) else { return }
        switch change.kind {
        case let .article(changed):
            guard let index = articles.firstIndex(where: { $0.id == changed.id }) else {
                if case .starred = selection, changed.isStarred { insertStarred(changed) }
                return
            }
            guard articles[index].isRead != changed.isRead
                    || articles[index].isStarred != changed.isStarred else { return }
            if articles[index].isRead, !changed.isRead { keptUnread.insert(changed.id) }
            changedDuringFetch.insert(changed.id)
            articles[index].isRead = changed.isRead
            articles[index].isStarred = changed.isStarred
        case .allRead:
            setAllRead()
        }
    }

    /// Adds an article just starred in another list at its place by date. One
    /// older than everything loaded arrives with a later page instead.
    private func insertStarred(_ article: Article) {
        guard hasLoaded else { return }
        let index = articles.firstIndex {
            ($0.publishedAt, $0.id) < (article.publishedAt, article.id)
        }
        guard index != nil || !hasMorePages else { return }
        let position = index ?? articles.count
        if position <= firstPageCount { firstPageCount += 1 }
        articles.insert(article, at: position)
    }

    /// Drops articles from the Starred list that have lost their star. They
    /// stay until the list next appears, so an accidental unstar can be
    /// undone.
    func removeUnstarred() {
        guard case .starred = selection, articles.contains(where: { !$0.isStarred }) else { return }
        firstPageCount = articles.prefix(firstPageCount).filter(\.isStarred).count
        articles.removeAll { !$0.isStarred }
    }

    private func setAllRead() {
        pendingPage = nil
        articles = articles.map { article in
            var article = article
            article.isRead = true
            return article
        }
    }

    private func broadcast(_ kind: StateChange.Kind) {
        Self.stateChanges.send(StateChange(source: ObjectIdentifier(self), kind: kind))
    }

    private func broadcastArticle(at index: Int) {
        broadcast(.article(articles[index]))
    }

    /// Fills the list from the cached pages for the current filter, when
    /// there are any.
    private func restoreFromCache() {
        guard selection != .search,
              let cached = launchCache.loadArticles(for: selection, unreadOnly: unreadOnly) else {
            keepsPlace = false
            return
        }
        var cachedArticles = cached.articles
        if unreadOnly, !keepsPlace {
            // The server's list leaves out the articles read last time, so
            // showing them would only make the rows jump when it arrives.
            let unread = cachedArticles.filter { !$0.isRead }
            if !unread.isEmpty { cachedArticles = unread }
        }
        articles = cachedArticles
        nextCursor = cached.nextCursor
        firstPageCount = cachedArticles.count
        firstPageCursor = cached.nextCursor
        fetchedAt = cached.fetchedAt
        isShowingCachedData = true
        isPagingPaused = pausesPaging(after: cachedArticles)
        if cachedArticles.isEmpty { keepsPlace = false }
    }

    // MARK: - Last place

    /// The article to open at launch, with its content if that is cached, so
    /// that the reader has it in its first frame.
    var articleToReopen: Article? {
        guard let id = restoredPlace?.openArticleID else { return nil }
        return articles.first { $0.id == id }
    }

    private func reopenArticle() {
        guard let id = articleToReopen?.id,
              let index = articles.firstIndex(where: { $0.id == id }) else { return }
        reopenedArticleID = id
        if let content = launchCache.loadContentNow(articleID: id) {
            articles[index].content = content
        }
    }

    /// The row to scroll to when the list first appears, if this launch
    /// returns to it.
    func takeTopArticleID() -> Int? {
        defer { restoredPlace?.topArticleID = nil }
        guard let id = restoredPlace?.topArticleID,
              articles.contains(where: { $0.id == id }) else { return nil }
        return id
    }

    /// Follows which rows are on screen, to record the list's position.
    func rowMoved(_ id: Int, isOnScreen: Bool) {
        if isOnScreen { visibleIDs.insert(id) } else { visibleIDs.remove(id) }
        guard selection != .search, restoredPlace?.topArticleID == nil,
              let top = articles.first(where: { visibleIDs.contains($0.id) }) else { return }
        LastPlace.shared.setTopArticle(top.id, in: selection.apiFeedID)
    }

    /// Leaves the position alone, since every row goes when the reader covers
    /// the list.
    func rowDisappeared(_ id: Int) {
        visibleIDs.remove(id)
    }

    /// Marks an article read because the reader opened it. The one that a
    /// launch reopens was opened before, so if it is unread the user has
    /// marked it so.
    func markReadOnOpening(_ article: Article) async {
        defer { reopenedArticleID = nil }
        guard article.id != reopenedArticleID else { return }
        await markRead(article)
    }

    /// Re-enables actions when the network path returns, and replaces a
    /// cached list left on screen by a failed load.
    private func connectivityChanged(isOffline: Bool) {
        // Views read `isOffline`, which depends on the monitor.
        objectWillChange.send()
        guard !isOffline else { return }
        lostConnection = false
        Task {
            if loadFailed {
                if articles.isEmpty || !selection.isStream { await load() } else { await refreshInPlace() }
            } else {
                // One due on returning to the app may have found no network.
                await checkForNewArticles()
            }
        }
    }

    /// True when there is no network path, or the latest request found no
    /// connection. Read and star changes, mark-all-read, and further pages
    /// are unavailable meanwhile.
    var isOffline: Bool {
        connectivity.isOffline || lostConnection
    }

    /// True while the list on screen is a cached copy because the server
    /// could not be reached, which the list notes with `fetchedAt`.
    var isShowingStaleData: Bool {
        isShowingCachedData && loadFailed
    }

    /// True once there is something to show: the cached first page, or the
    /// server's answer to the first load. Gates the empty state so it never
    /// flashes before data arrives.
    var isReady: Bool {
        hasLoaded || isShowingCachedData
    }

    /// True while the server reports another page after the loaded ones.
    var hasMorePages: Bool {
        nextCursor != nil
    }

    /// The first loaded article after the end-of-list page's anchor, or nil
    /// when none has loaded. A refresh that drops the anchor also clears
    /// this, leaving the reader on the end-of-list page.
    var articleAfterEndOfList: Article? {
        guard let endOfListAnchorID,
              let index = articles.firstIndex(where: { $0.id == endOfListAnchorID }),
              articles.indices.contains(index + 1) else { return nil }
        return articles[index + 1]
    }

    /// The number of loaded articles still unread.
    var unreadLoadedCount: Int {
        articles.filter { !$0.isRead }.count
    }

    /// The ID the reader should show after moving one article forward
    /// (`offset` 1) or back (`offset` -1) from `currentID`, or nil when
    /// there is nowhere to go.
    ///
    /// Moving forward from the last loaded article lands on the end-of-list
    /// page (`endOfListID`) at once, whatever the read state of the list,
    /// and starts a background search for further pages. From the
    /// end-of-list page, moving back returns to the article it follows, and
    /// moving forward continues into any article loaded since. With no
    /// current article, or one that is no longer loaded, the move selects
    /// the first article.
    func destination(from currentID: Int?, offset: Int) -> Int? {
        guard !articles.isEmpty else { return nil }
        if currentID == Self.endOfListID {
            if offset > 0 { return articleAfterEndOfList?.id }
            if let endOfListAnchorID, articles.contains(where: { $0.id == endOfListAnchorID }) {
                return endOfListAnchorID
            }
            return articles[articles.count - 1].id
        }
        guard let index = articles.firstIndex(where: { $0.id == currentID }) else {
            return articles[0].id
        }
        let target = index + offset
        if articles.indices.contains(target) {
            // Approaching the end of the loaded pages: fetch the next one so
            // "next" keeps working past the page boundary.
            if offset > 0, target >= articles.count - 3, !isPagingPaused {
                Task { await loadMore() }
            }
            return articles[target].id
        }
        guard offset > 0 else { return nil }
        endOfListAnchorID = articles[index].id
        searchForMore()
        return Self.endOfListID
    }

    /// Loads further pages in the background until one adds an article
    /// after the end-of-list anchor, paging pauses, the server has no more,
    /// or a fetch fails. No-op while a search is already running.
    private func searchForMore() {
        guard searchTask == nil, hasMorePages, !isPagingPaused else { return }
        isSearchingForMore = true
        searchTask = Task {
            while !Task.isCancelled, hasMorePages, !isPagingPaused, articleAfterEndOfList == nil {
                guard await loadMore() else { break }
            }
            // A cancelled search has already been cleared, and a newer one
            // may have taken its place.
            guard !Task.isCancelled else { return }
            isSearchingForMore = false
            searchTask = nil
        }
    }

    /// Stops the end-of-list search and forgets its anchor, for a reload
    /// that replaces the list.
    private func resetEndOfList() {
        searchTask?.cancel()
        searchTask = nil
        isSearchingForMore = false
        endOfListAnchorID = nil
    }

    /// The list's first load. One that this launch returned the user to is
    /// checked without moving anything; any other shows the server's list.
    /// No-op once loaded or under way: a launch can open on the reader, with
    /// the list behind it.
    func loadFirstIfNeeded() async {
        guard !hasLoaded, !isLoadingFirst else { return }
        isLoadingFirst = true
        defer { isLoadingFirst = false }
        if keepsPlace { await refreshInPlace() } else { await load() }
    }

    /// Checks the articles on screen against the server's first page without
    /// adding, removing, or moving any: read and star changes made elsewhere
    /// are copied, and new articles wait behind the New Articles button. A
    /// failure shows only the banner above a cached list.
    private func refreshInPlace() async {
        guard !isCheckingForNew else { return }
        isCheckingForNew = true
        defer { isCheckingForNew = false }
        keepsPlace = false
        let requestedFilter = unreadOnly
        let requestedList = fetchedAt
        changedDuringFetch = []
        do {
            let page = try await fetchPage()
            // A load or a filter change replaced the list meanwhile.
            guard unreadOnly == requestedFilter, fetchedAt == requestedList else { return }
            checkedForNewAt = Date()
            hasLoaded = true
            isShowingCachedData = false
            loadFailed = false
            lostConnection = false
            retryContentMissingOffline()
            adopt(page)
        } catch {
            guard unreadOnly == requestedFilter, fetchedAt == requestedList else { return }
            loadFailed = !(error is CancellationError)
            handle(error, isQuiet: true)
            hasLoaded = true
        }
    }

    /// Copies the state of the articles in `page` to the list, and holds the
    /// page for the New Articles button if it has any the list lacks.
    private func adopt(_ page: PaginatedArticles) {
        let fresh = Dictionary(page.articles.map { ($0.id, $0) }, uniquingKeysWith: { first, _ in first })
        var updated = articles
        for index in updated.indices where !changedDuringFetch.contains(updated[index].id) {
            let article = updated[index]
            if let server = fresh[article.id] {
                updated[index].isRead = server.isRead
                updated[index].isStarred = server.isStarred
            } else if unreadOnly, page.covers(article) {
                // Unread articles only, and this is no longer among them.
                updated[index].isRead = true
            }
        }
        let hasNew = !newArticles(in: page).isEmpty
        // Set before the articles so that it is saved with them.
        if !hasNew { fetchedAt = Date() }
        articles = updated
        pendingPage = hasNew ? page : nil
        if articles.isEmpty { showNewArticles() }
    }

    /// Loads the first page, discarding any previously loaded pages. Used
    /// for the initial load, pull-to-refresh, and filter and query changes.
    func load() async {
        resetEndOfList()
        if selection == .search, searchQuery.isEmpty {
            hasLoaded = true
            return
        }
        let requestedFilter = unreadOnly
        let requestedQuery = searchQuery
        do {
            let page = try await fetchPage()
            // The filter or query changed while this was in flight; the
            // load that change started owns the list now.
            guard unreadOnly == requestedFilter, searchQuery == requestedQuery else { return }
            replaceList(with: page)
        } catch {
            guard unreadOnly == requestedFilter, searchQuery == requestedQuery else { return }
            loadFailed = !(error is CancellationError)
            // A cached list has a banner saying that it could not be
            // refreshed.
            handle(error, isQuiet: isShowingCachedData && !articles.isEmpty)
        }
        hasLoaded = true
    }

    /// Puts a first page from the server on screen in place of the list.
    private func replaceList(with page: PaginatedArticles) {
        pendingPage = nil
        firstPageCount = page.articles.count
        firstPageCursor = page.nextCursor
        nextCursor = page.nextCursor
        isPagingPaused = pausesPaging(after: page.articles)
        isShowingCachedData = false
        loadFailed = false
        lostConnection = false
        fetchedAt = Date()
        // Set before the articles so their write to the cache goes
        // through.
        hasLoaded = true
        articles = keepingLoadedContent(page.articles)
        retryContentMissingOffline()
    }

    /// Fetches content that could not be fetched offline. The reader does so
    /// only when an article opens, so one open now would otherwise wait on a
    /// placeholder.
    private func retryContentMissingOffline() {
        let missingOffline = contentMissingOffline
        contentUnavailable.subtract(missingOffline)
        contentMissingOffline = []
        for id in missingOffline {
            Task { await loadContent(for: id) }
        }
    }

    private func pausesPaging(after page: [Article]) -> Bool {
        selection.isStream && unreadOnly && page.isEmpty
    }

    /// True while a check has found articles the list does not show yet.
    var hasNewArticles: Bool {
        pendingPage != nil
    }

    /// The number of articles waiting behind the New Articles button. Only
    /// one page is fetched, so `pageSize` can mean that there are more.
    var newArticleCount: Int {
        pendingPage.map { newArticles(in: $0).count } ?? 0
    }

    /// Looks for new articles whatever the time since the last check, when
    /// the server's unread count for this list shows that there are some: it
    /// has gone up from `oldCount`, or the list has nothing unread left. An
    /// unread count beside a list without unread articles is a dead end.
    func checkForNewArticles(unreadCount: Int, oldCount: Int) async {
        guard unreadCount > oldCount || (unreadCount > 0 && unreadLoadedCount == 0),
              !hasNewArticles,
              // The check made on returning to the app is just as fresh.
              Date().timeIntervalSince(checkedForNewAt ?? .distantPast) > 30 else { return }
        await checkForNewArticles(isDue: true)
    }

    /// Looks for articles published since the list loaded, for a return to
    /// the app. It leaves the rows where they are and sets `hasNewArticles`,
    /// except that an empty list shows them at once. Articles read or starred
    /// on another device are updated in place. No-op for lists other than
    /// feeds, and, unless `isDue`, within `newArticleCheckInterval` of the
    /// last load or check. Failures are silent, since the user did not ask for the check.
    func checkForNewArticles(isDue: Bool = false) async {
        let last = max(fetchedAt ?? .distantPast, checkedForNewAt ?? .distantPast)
        guard hasLoaded, selection.isStream, !isOffline, !isCheckingForNew,
              isDue || Date().timeIntervalSince(last) >= Self.newArticleCheckInterval else { return }
        isCheckingForNew = true
        defer { isCheckingForNew = false }
        let requestedFilter = unreadOnly
        let requestedList = fetchedAt
        changedDuringFetch = []
        do {
            let page = try await fetchPage()
            // A load or a filter change replaced the list meanwhile.
            guard unreadOnly == requestedFilter, fetchedAt == requestedList else { return }
            checkedForNewAt = Date()
            adopt(page)
        } catch NetworkError.unauthorized {
            onSessionExpired()
        } catch {}
    }

    /// The unread articles in `page` that are missing from the list. Older
    /// ones than the list has loaded do not count while it has unread
    /// articles: in an unread-only list they move onto the first page as the
    /// ones above them are read. Once everything in the list is read, they
    /// are what comes next. Feeds often deliver articles hours after the date
    /// on them, so a short list can be newer than the articles just arrived.
    private func newArticles(in page: PaginatedArticles) -> [Article] {
        let loadedIDs = Set(articles.map(\.id))
        let oldest = hasMorePages && unreadLoadedCount > 0 ? articles.last?.publishedAt : nil
        return page.articles.filter { article in
            !article.isRead && !loadedIDs.contains(article.id)
                && article.publishedAt >= oldest ?? .distantPast
        }
    }

    /// Replaces the list with the page `checkForNewArticles()` found. Read
    /// and star changes made here since the check are kept, and so is the
    /// article with `openID`, which the reader may be showing.
    func showNewArticles(keeping openID: Int? = nil) {
        guard let pendingPage else { return }
        let current = Dictionary(articles.map { ($0.id, $0) }, uniquingKeysWith: { first, _ in first })
        var fresh = pendingPage.articles.compactMap { article -> Article? in
            guard let known = current[article.id] else { return article }
            var article = article
            article.isRead = known.isRead
            article.isStarred = known.isStarred
            return unreadOnly && article.isRead && article.id != openID ? nil : article
        }
        if let openID, let open = current[openID], !fresh.contains(where: { $0.id == openID }) {
            let index = fresh.firstIndex { ($0.publishedAt, $0.id) < (open.publishedAt, open.id) }
            fresh.insert(open, at: index ?? fresh.count)
        }
        replaceList(with: PaginatedArticles(articles: fresh, nextCursor: pendingPage.nextCursor))
    }

    private func fetchPage(after cursor: String? = nil) async throws -> PaginatedArticles {
        switch selection {
        case .all, .feed:
            return try await client.getArticles(feedID: selection.apiFeedID, cursor: cursor, unreadOnly: unreadOnly,
                                                limit: Self.pageSize)
        case .starred:
            return try await client.getStarredArticles(cursor: cursor)
        case .search:
            return try await client.searchArticles(query: searchQuery, cursor: cursor)
        }
    }

    /// Runs a search for `searchText`, or clears the results when it is
    /// blank. No-op when the list already shows that search.
    func search() async {
        // The server accepts up to 200 characters.
        let query = String(searchText.trimmingCharacters(in: .whitespacesAndNewlines).prefix(200))
        guard query != searchQuery else { return }
        searchQuery = query
        await clearAndLoad()
    }

    /// `fresh` with the full content already fetched for any of its
    /// articles carried over, which the list API omits. The reader fetches
    /// content only when an article opens, so an article open across a
    /// reload would otherwise lose its content.
    private func keepingLoadedContent(_ fresh: [Article]) -> [Article] {
        var loaded: [Int: String] = [:]
        for article in articles where !article.content.isEmpty {
            loaded[article.id] = article.content
        }
        guard !loaded.isEmpty else { return fresh }
        return fresh.map { article in
            guard article.content.isEmpty, let content = loaded[article.id] else { return article }
            var article = article
            article.content = content
            return article
        }
    }

    /// Appends the next page, and returns whether a page was loaded. While
    /// a page is already loading, waits for that fetch and returns its
    /// result. No-op when the cursor is exhausted.
    @discardableResult
    func loadMore() async -> Bool {
        if let loadMoreTask {
            return await loadMoreTask.value
        }
        guard let cursor = nextCursor, !isOffline else { return false }
        let task = Task { await loadPage(after: cursor) }
        loadMoreTask = task
        let loaded = await task.value
        loadMoreTask = nil
        return loaded
    }

    /// Resumes paging after `isPagingPaused`, for a few pages or until one
    /// has articles.
    func lookForOlder() async {
        guard !isLookingForOlder else { return }
        isLookingForOlder = true
        defer { isLookingForOlder = false }
        for _ in 0..<5 {
            guard hasMorePages, isPagingPaused, await loadMore() else { return }
        }
    }

    private func loadPage(after cursor: String) async -> Bool {
        isLoadingMore = true
        defer { isLoadingMore = false }
        let requestedQuery = searchQuery
        do {
            let page = try await fetchPage(after: cursor)
            // A refresh, or a new filter or query, replaced the list during
            // the fetch; this page belongs to the old one.
            guard nextCursor == cursor, searchQuery == requestedQuery else { return false }
            // New articles arriving between page fetches can shift the
            // windows; drop any rows the list already has.
            let loadedIDs = Set(articles.map(\.id))
            let isCached = firstPageCount == articles.count && firstPageCount < Self.cachedArticleLimit
            let added = page.articles.filter { !loadedIDs.contains($0.id) }
            nextCursor = page.nextCursor
            if isCached {
                firstPageCount += added.count
                firstPageCursor = page.nextCursor
            }
            articles += added
            isPagingPaused = pausesPaging(after: page.articles)
            return true
        } catch {
            handle(error)
            return false
        }
    }

    func toggleUnreadFilter() async {
        unreadOnly.toggle()
        LastPlace.shared.setUnreadOnly(unreadOnly, in: selection.apiFeedID)
        await clearAndLoad()
    }

    /// Empties the list and loads it again, for a change to what it shows.
    private func clearAndLoad() async {
        // Cleared before the articles, so emptying the list does not
        // overwrite the cache, and the other filter's cache is not written
        // while it is restored.
        hasLoaded = false
        keepsPlace = false
        restoredPlace = nil
        visibleIDs = []
        isShowingCachedData = false
        loadFailed = false
        fetchedAt = nil
        firstPageCount = 0
        firstPageCursor = nil
        savesToCache = false
        articles = []
        nextCursor = nil
        isPagingPaused = false
        pendingPage = nil
        restoreFromCache()
        savesToCache = true
        await load()
    }

    /// Fetches the full content of the article with `id` and fills it into
    /// the list, like the web app does on selection: the list API often
    /// omits content, leaving only the truncated description. Safe to call
    /// repeatedly (the reader prefetches neighbours); requests already
    /// satisfied, in flight, or known to fail are no-ops.
    ///
    /// Content fetched once is kept in `LaunchCache` and read from there
    /// afterwards, which is what lets the reader work offline. Without a
    /// connection, an article never fetched shows its description until a
    /// connection returns and the list reloads.
    func loadContent(for id: Int) async {
        guard let index = articles.firstIndex(where: { $0.id == id }),
              articles[index].content.isEmpty,
              !contentFetches.contains(id),
              !contentUnavailable.contains(id) else { return }
        contentFetches.insert(id)
        defer { contentFetches.remove(id) }
        if let cached = await launchCache.loadContent(articleID: id) {
            if let index = articles.firstIndex(where: { $0.id == id }) {
                articles[index].content = cached
            }
            return
        }
        guard !isOffline else {
            markContentMissingOffline(id)
            return
        }
        do {
            let full = try await client.getArticle(id: id)
            guard let index = articles.firstIndex(where: { $0.id == id }) else { return }
            if full.content.isEmpty {
                contentUnavailable.insert(id)
            } else {
                articles[index].content = full.content
                launchCache.saveContent(full.content, articleID: id)
            }
        } catch {
            // A cancelled fetch (navigating away mid-load) may be retried
            // later; only real failures fall back to the description.
            guard !Task.isCancelled else { return }
            switch error {
            case NetworkError.unauthorized:
                onSessionExpired()
                contentUnavailable.insert(id)
            case NetworkError.noConnection:
                lostConnection = true
                markContentMissingOffline(id)
            default:
                contentUnavailable.insert(id)
            }
        }
    }

    private func markContentMissingOffline(_ id: Int) {
        contentUnavailable.insert(id)
        contentMissingOffline.insert(id)
    }

    /// Marks `article` read, optimistically in the list and then on the
    /// server. Articles already read are left alone so re-opening one does
    /// not disturb server-side unread counts. Offline the article stays
    /// unread, so opening it from the cache changes nothing.
    func markRead(_ article: Article) async {
        await setRead(article, isRead: true)
    }

    /// Sets the read state of `article`, optimistically in the list and then
    /// on the server, reverting on failure. No-op when the state already
    /// matches, so server-side unread counts are never double-adjusted, and
    /// while offline.
    func setRead(_ article: Article, isRead: Bool) async {
        guard !isOffline,
              article.isRead != isRead,
              let index = articles.firstIndex(where: { $0.id == article.id }) else { return }
        if isRead { keptUnread.remove(article.id) } else { keptUnread.insert(article.id) }
        articles[index].isRead = isRead
        changedDuringFetch.insert(article.id)
        broadcastArticle(at: index)
        reportUnreadChange(for: article, isRead: isRead)
        do {
            try await client.markRead(articleID: article.id,
                                      isRead: isRead,
                                      feedID: article.feedId,
                                      wasRead: !isRead)
        } catch {
            if let index = articles.firstIndex(where: { $0.id == article.id }) {
                articles[index].isRead = !isRead
                broadcastArticle(at: index)
            }
            reportUnreadChange(for: article, isRead: !isRead)
            handle(error)
        }
    }

    /// Marks the article with `id` read, along with any above it that a fast
    /// scroll skipped. Articles the user marked unread stay that way.
    func markReadThrough(_ id: Int) {
        guard !isOffline, let index = articles.firstIndex(where: { $0.id == id }) else { return }
        let passed = articles[...index].filter { !$0.isRead && !keptUnread.contains($0.id) }.map(\.id)
        guard !passed.isEmpty else { return }
        Task {
            for id in passed {
                // Another scroll event may have marked it meanwhile.
                guard let article = articles.first(where: { $0.id == id }), !article.isRead else { continue }
                await markRead(article)
            }
        }
    }

    private func reportUnreadChange(for article: Article, isRead: Bool) {
        guard article.publishedAt >= Date().addingTimeInterval(-Self.unreadCountWindow) else { return }
        onUnreadCountChange(article.feedId, isRead ? -1 : 1)
    }

    /// Toggles the star on `article`, optimistically in the list and then on
    /// the server, reverting on failure. No-op while offline.
    func toggleStar(_ article: Article) async {
        guard !isOffline, let index = articles.firstIndex(where: { $0.id == article.id }) else { return }
        articles[index].isStarred.toggle()
        changedDuringFetch.insert(article.id)
        broadcastArticle(at: index)
        do {
            try await client.toggleStar(articleID: article.id)
        } catch {
            if let index = articles.firstIndex(where: { $0.id == article.id }) {
                articles[index].isStarred.toggle()
                broadcastArticle(at: index)
            }
            handle(error)
        }
    }

    /// Marks every article read. The endpoint is account-wide, so this is
    /// only offered from the All Articles list; loaded rows update in place
    /// after the server confirms.
    func markAllRead() async {
        guard !isOffline else { return }
        do {
            try await client.markAllRead()
            setAllRead()
            broadcast(.allRead)
        } catch {
            handle(error)
        }
    }

    /// Writes the first pages back to the cache after any change to them, such
    /// as a read or star toggle. Full content is left out: it is fetched
    /// again when an article opens, and would make every write large.
    /// The full content is kept separately, per article.
    private func saveToCache() {
        guard savesToCache, isReady, selection != .search else { return }
        let page = articles.prefix(firstPageCount).map { article in
            var article = article
            article.content = ""
            return article
        }
        launchCache.saveArticles(.init(articles: page, nextCursor: firstPageCursor, fetchedAt: fetchedAt),
                                 for: selection,
                                 unreadOnly: unreadOnly)
    }

    private func handle(_ error: Error, isQuiet: Bool = false) {
        if error is CancellationError { return }
        switch error {
        case NetworkError.unauthorized:
            onSessionExpired()
            return
        case NetworkError.noConnection:
            lostConnection = true
            // The list notes that it is offline; an alert adds nothing
            // while there are articles to read, and would appear on every
            // pause in typing a search.
            if !articles.isEmpty || selection == .search { return }
        default:
            break
        }
        if !isQuiet { errorMessage = error.localizedDescription }
    }
}
