import SwiftUI
import UniformTypeIdentifiers

/// iPad and Mac root: a three-column split view (feeds sidebar, article
/// list, reader) mirroring the web app's three-pane layout. The system-provided
/// sidebar toggle collapses columns, and in portrait the sidebar overlays
/// instead of tiling. Hardware keyboard shortcuts match the web app:
/// j/k select the next/previous article, m toggles read, s toggles the
/// star, and r refreshes every feed.
///
/// The sidebar starts with nothing selected; once the feed list has data,
/// cached from the last session or loaded, `selectAllArticlesIfNeeded` picks All Articles for an account
/// with subscriptions, or opens the sidebar for a brand-new account so its
/// welcome screen is reachable instead of an empty All Articles list.
///
/// On macOS this view is also the menu bar's target: it publishes its
/// actions as a focused scene value for `ReaderCommands` and hosts the
/// sheets, panels, and dialogs those commands raise.
struct SplitRootView: View {
    @StateObject private var feedViewModel = FeedListViewModel()
    @State private var columnVisibility: NavigationSplitViewVisibility =
        LastPlace.shared.restoredSidebarShown.map { $0 ? .all : .doubleColumn } ?? .automatic
    @State private var feedSelection: FeedSelection?
    @State private var articleViewModel: ArticleListViewModel?
    @State private var selectedArticleID: Int?
    @State private var isSearchFocused = false
    @Environment(\.scenePhase) private var scenePhase
    /// When the app last went to the background, until it returns.
    @State private var leftAt: Date?
    /// The return that this launch is, if it reopens the last place.
    @State private var launchVisit = Visit(leftAt: LastPlace.shared.restoredAt)

    /// One return to the app.
    private struct Visit {
        let leftAt: Date?
        let returnedAt = Date()
    }

    #if os(macOS)
    @EnvironmentObject private var authManager: AuthManager
    /// The View menu's Open in Browser command. Mac apps hand external pages
    /// to the default browser, which is also where the reader's own toolbar
    /// button sends them.
    @Environment(\.openURL) private var openURL
    /// The File menu's OPML commands, which reach the API without the
    /// Settings window being open.
    @StateObject private var opml = OPMLActionModel()
    @State private var showingAddFeed = false
    @State private var showingMarkAllReadConfirmation = false
    #endif

    var body: some View {
        menuBarSupport(splitView)
    }

    private var splitView: some View {
        NavigationSplitView(columnVisibility: $columnVisibility) {
            FeedListView(viewModel: feedViewModel,
                         sidebarSelection: $feedSelection,
                         refreshAction: refreshAllPanes)
                .splitColumnWidth(min: 180, ideal: 240, max: 360)
        } content: {
            if let articleViewModel, let feedSelection {
                articleList(articleViewModel, selection: feedSelection)
                    .id(feedSelection)
                    .splitColumnWidth(min: 260, ideal: 340, max: 520)
            } else {
                EmptyStateView(systemImage: "tray.full",
                               title: "No Feed Selected",
                               message: "Choose a feed from the sidebar.")
                    .splitColumnWidth(min: 260, ideal: 340, max: 520)
            }
        } detail: {
            if let articleViewModel, let articleID = selectedArticleID {
                ArticleReaderView(viewModel: articleViewModel,
                                  currentID: readerSelection(fallback: articleID))
            } else {
                EmptyStateView(systemImage: "doc.text",
                               title: "No Article Selected",
                               message: "Choose an article from the list.")
            }
        }
        .navigationSplitViewStyle(.balanced)
        .onChange(of: feedSelection) { selection in
            let viewModel = selection.map(makeArticleViewModel)
            articleViewModel = viewModel
            selectedArticleID = viewModel?.articleToReopen?.id
            LastPlace.shared.setList(selection?.apiFeedID)
            if selection == .search { focusSearchField() } else { isSearchFocused = false }
        }
        .onChange(of: selectedArticleID) { articleID in
            guard let feedSelection, articleID != ArticleListViewModel.endOfListID else { return }
            LastPlace.shared.setOpenArticle(articleID, in: feedSelection.apiFeedID)
        }
        .onChange(of: columnVisibility) { visibility in
            LastPlace.shared.setSidebarShown(visibility == .all ? true : visibility == .doubleColumn ? false : nil)
        }
        #if os(macOS)
        // Opening a result otherwise leaves the cursor in the search field,
        // where the single-key shortcuts would type.
        .onChange(of: selectedArticleID) { articleID in
            if articleID != nil { isSearchFocused = false }
        }
        #endif
        // The feed list may already hold the last session's data, which
        // onChange does not report.
        .onAppear { selectAllArticlesIfNeeded() }
        .onChange(of: feedViewModel.hasLoaded) { _ in selectAllArticlesIfNeeded() }
        .onChange(of: feedViewModel.feeds.count) { _ in selectAllArticlesIfNeeded() }
        .onChange(of: scenePhase) { phase in
            if phase != .active { LastPlace.shared.save() }
            // Read-state changes adjust the sidebar's badges locally; resync
            // with the server on returning to the app, which also picks up
            // reads made on other devices.
            if phase == .background { leftAt = Date() }
            guard phase == .active else { return }
            let visit = Visit(leftAt: leftAt)
            leftAt = nil
            guard feedViewModel.hasLoaded else { return }
            Task { await update(for: visit) }
        }
        .background(shortcutButtons)
    }

    @ViewBuilder
    private func articleList(_ viewModel: ArticleListViewModel, selection: FeedSelection) -> some View {
        let list = ArticleListView(viewModel: viewModel,
                                   selection: selection,
                                   selectedArticleID: $selectedArticleID,
                                   refreshAction: refreshAllPanes,
                                   markAllReadAction: markAllReadAndRefreshCounts,
                                   showNewArticlesAction: showNewArticles,
                                   onReopened: {
                                       showNewArticles(on: launchVisit, leaving: viewModel.articleToReopen?.id)
                                   })
        if selection == .search {
            list.articleSearch(viewModel, isFocused: $isSearchFocused)
        } else {
            list
        }
    }

    /// Opens Search with the cursor in its field, revealing the list column
    /// if it is hidden, as it is on an iPad in portrait.
    private func showSearch() {
        if columnVisibility != .all { columnVisibility = .doubleColumn }
        feedSelection = .search
        focusSearchField()
    }

    /// Puts the cursor in the search field. A Mac moves it only when the
    /// value turns true with the field already on screen, and leaves the
    /// value true when the cursor goes elsewhere, so it is reset first.
    private func focusSearchField() {
        #if os(macOS)
        isSearchFocused = false
        Task {
            try? await Task.sleep(nanoseconds: 100_000_000)
            isSearchFocused = feedSelection == .search
        }
        #else
        isSearchFocused = true
        #endif
    }

    /// Builds the article list for a sidebar selection, reporting read-state
    /// changes to the sidebar so its unread badges stay current.
    private func makeArticleViewModel(for selection: FeedSelection) -> ArticleListViewModel {
        let viewModel = ArticleListViewModel(selection: selection)
        viewModel.onUnreadCountChange = { [feedViewModel] feedID, delta in
            feedViewModel.adjustUnreadCount(feedID: feedID, by: delta)
        }
        return viewModel
    }

    /// Picks the initial sidebar selection once the feed list has data, from
    /// the cache or the server:
    /// the one selected when the app was last used, or else
    /// All Articles for an account with subscriptions (so unread articles
    /// are visible without a trip to the sidebar), or nothing for a
    /// brand-new account, forcing the sidebar open so the welcome screen's
    /// "Add Your First Feed" is reachable instead of hidden behind an empty
    /// All Articles list. Only runs once, before any explicit selection.
    private func selectAllArticlesIfNeeded() {
        guard feedViewModel.isReady, feedSelection == nil else { return }
        if feedViewModel.feeds.isEmpty {
            columnVisibility = .all
        } else {
            let selection = lastSelection
            LastPlace.shared.restoreOnly(selection.apiFeedID)
            feedSelection = selection
        }
    }

    /// The sidebar row that was selected when the app was last used, or All
    /// Articles. A search is not repeated.
    private var lastSelection: FeedSelection {
        switch LastPlace.shared.restoredList {
        case FeedSelection.starred.apiFeedID:
            return .starred
        case let list?:
            return feedViewModel.feeds.first { String($0.id) == list }.map(FeedSelection.feed) ?? .all
        case nil:
            return .all
        }
    }

    /// Pull-to-refresh (either pane) and the r shortcut: one server-side
    /// refresh that updates all three panes. The sidebar reloads its feeds
    /// and counts, the article list re-queries, and the reader opens the
    /// first newly arrived unread article.
    private func refreshAllPanes() async {
        await feedViewModel.refresh()
        guard let articleViewModel else { return }
        let knownIDs = Set(articleViewModel.articles.map(\.id))
        await articleViewModel.load()
        // The selection changing mid-refresh replaces the view model; the
        // new articles belong to the old list, so leave the reader alone.
        guard articleViewModel === self.articleViewModel,
              articleViewModel.selection.isStream,
              let firstNew = articleViewModel.articles.first(where: {
                  !$0.isRead && !knownIDs.contains($0.id)
              }) else { return }
        selectedArticleID = firstNew.id
    }

    /// Brings the counts and the list up to date on returning to the app.
    private func update(for visit: Visit) async {
        guard let viewModel = articleViewModel else {
            return await feedViewModel.refreshUnreadCounts()
        }
        let openID = selectedArticleID
        let wasEmpty = viewModel.articles.isEmpty
        let oldCount = unreadCount(for: viewModel.selection)
        async let counts: Void = feedViewModel.refreshUnreadCounts()
        await viewModel.checkForNewArticles()
        showNewArticles(on: visit, leaving: openID)
        await counts
        await viewModel.checkForNewArticles(unreadCount: unreadCount(for: viewModel.selection), oldCount: oldCount)
        showNewArticles(on: visit, leaving: openID)
        // An empty list has shown them already.
        if wasEmpty, viewModel === articleViewModel, viewModel.selection.isStream, selectedArticleID == nil {
            selectedArticleID = viewModel.articles.first { !$0.isRead }?.id
        }
    }

    private func unreadCount(for selection: FeedSelection) -> Int {
        switch selection {
        case .all: return feedViewModel.totalUnread
        case let .feed(feed): return feedViewModel.unreadCount(for: feed)
        case .starred, .search: return 0
        }
    }

    /// Goes to the new articles, if there are any, when the user is likely to
    /// be back for them: after some time away, and with nothing under way that
    /// this would interrupt. Otherwise they stay behind the New Articles
    /// button.
    private func showNewArticles(on visit: Visit, leaving openID: Int?) {
        #if os(iOS)
        guard let articleViewModel, articleViewModel.hasNewArticles,
              let leftAt = visit.leftAt,
              // The answer took so long that the user has settled in.
              Date().timeIntervalSince(visit.returnedAt) < 10,
              selectedArticleID == openID,
              LastPlace.shared.touchedAt < visit.returnedAt,
              !UIApplication.shared.isPresentingScreen else { return }
        let timeAway = visit.returnedAt.timeIntervalSince(leftAt)
        guard timeAway >= ArticleListViewModel.newArticleCheckInterval,
              timeAway >= LastPlace.maxAge || !LastPlace.shared.isPartwayThrough(articleID: openID) else { return }
        showNewArticles()
        #endif
    }

    /// Adds the new articles to the list and opens the first unread one. The
    /// article that was open stays in the list.
    private func showNewArticles() {
        guard let articleViewModel else { return }
        let openID = selectedArticleID
        articleViewModel.showNewArticles(keeping: openID)
        if let first = articleViewModel.articles.first(where: { !$0.isRead && $0.id != openID }) {
            selectedArticleID = first.id
        }
    }

    /// Mark All Read from the toolbar or the menu: marks every article read,
    /// then refreshes the sidebar's unread badges, which the account-wide
    /// endpoint has just zeroed.
    private func markAllReadAndRefreshCounts() async {
        guard let articleViewModel else { return }
        await articleViewModel.markAllRead()
        await feedViewModel.refreshUnreadCounts()
    }

    /// The reader drives article selection through this binding, so its
    /// previous/next controls also move the list highlight.
    private func readerSelection(fallback articleID: Int) -> Binding<Int> {
        Binding(
            get: { selectedArticleID ?? articleID },
            set: { selectedArticleID = $0 }
        )
    }

    // MARK: - Keyboard shortcuts

    /// Buttons with zero opacity still register their keyboard shortcuts,
    /// which is what makes these work without visible chrome.
    private var shortcutButtons: some View {
        Group {
            Button("Next Article") { moveSelection(1) }
                .keyboardShortcut("j", modifiers: [])
            Button("Previous Article") { moveSelection(-1) }
                .keyboardShortcut("k", modifiers: [])
            Button("Mark Read or Unread") { toggleSelectedRead() }
                .keyboardShortcut("m", modifiers: [])
            Button("Star or Unstar") { toggleSelectedStar() }
                .keyboardShortcut("s", modifiers: [])
            Button("Refresh Feeds") { Task { await refreshAllPanes() } }
                .keyboardShortcut("r", modifiers: [])
            #if os(iOS)
            // Macs have these in the View menu.
            Button("Search Articles") { showSearch() }
                .keyboardShortcut("f")
            ReaderTextSizeButtons()
            #endif
        }
        .opacity(0)
        .accessibilityHidden(true)
    }

    private var selectedArticle: Article? {
        guard let articleViewModel, let selectedArticleID else { return nil }
        return articleViewModel.articles.first { $0.id == selectedArticleID }
    }

    /// The j and k shortcuts and the menu commands. Shares the reader's
    /// rules: forward from the last article lands on the end-of-list page,
    /// and back from there returns to the article it follows.
    private func moveSelection(_ offset: Int) {
        guard let viewModel = articleViewModel,
              let destination = viewModel.destination(from: selectedArticleID, offset: offset) else { return }
        selectedArticleID = destination
    }

    private func toggleSelectedRead() {
        guard let viewModel = articleViewModel, let article = selectedArticle else { return }
        Task { await viewModel.setRead(article, isRead: !article.isRead) }
    }

    private func toggleSelectedStar() {
        guard let viewModel = articleViewModel, let article = selectedArticle else { return }
        Task { await viewModel.toggleStar(article) }
    }

    // MARK: - Menu bar

    #if os(macOS)
    /// Everything the File and View menu commands need: the presentations
    /// they raise, and the actions themselves, published for whichever
    /// window is frontmost.
    ///
    /// SwiftUI honours one sheet-style presentation per view, and on macOS
    /// the file panels, the confirmation dialog, and the alert are all
    /// sheets. Attaching them to one view leaves only the first of them
    /// working, so each hangs off its own zero-size background instead.
    @ViewBuilder
    private func menuBarSupport<Content: View>(_ content: Content) -> some View {
        content
            .sheet(isPresented: $showingAddFeed) {
                AddFeedView { url in
                    try await feedViewModel.addFeed(url: url)
                }
            }
            .background(markAllReadConfirmation)
            .background(opmlImporter)
            .background(opmlExporter)
            .background(opmlAlert)
            .focusedSceneValue(\.readerActions, readerActions)
            .task {
                opml.onSessionExpired = { authManager.sessionExpired() }
            }
    }

    private var markAllReadConfirmation: some View {
        presentationHost
            .confirmationDialog("Mark all articles as read?",
                                isPresented: $showingMarkAllReadConfirmation,
                                titleVisibility: .visible) {
                Button("Mark All Read") { markAllRead() }
            }
    }

    private var opmlImporter: some View {
        presentationHost
            .fileImporter(isPresented: $opml.isImporting,
                          allowedContentTypes: UTType.opmlImportTypes) { result in
                switch result {
                case .success(let url):
                    Task { await opml.importFile(at: url) }
                case .failure(let error):
                    opml.report(error)
                }
            }
    }

    private var opmlExporter: some View {
        presentationHost
            .fileExport(item: $opml.export) { opml.report(message: $0) }
    }

    private var opmlAlert: some View {
        presentationHost
            .alert(opml.alert?.title ?? "", isPresented: alertBinding) {
                Button("OK", role: .cancel) {}
            } message: {
                Text(opml.alert?.message ?? "")
            }
    }

    /// Carries one presentation and nothing else, so it never covers or
    /// intercepts anything in the window it sits behind.
    private var presentationHost: some View {
        Color.clear.allowsHitTesting(false)
    }

    private var readerActions: ReaderActions {
        ReaderActions(
            addFeed: { showingAddFeed = true },
            importOPML: { opml.beginImport() },
            exportOPML: { Task { await opml.exportSubscriptions() } },
            refresh: { Task { await refreshAllPanes() } },
            selectNextArticle: articleViewModel.map { _ in { moveSelection(1) } },
            selectPreviousArticle: articleViewModel.map { _ in { moveSelection(-1) } },
            // Absent unless an article with an openable source URL is
            // selected, the same rule the reader toolbar's button follows.
            openArticleInBrowser: SafariItem(selectedArticle.flatMap { URL(string: $0.url) })
                .map { page in { openURL(page.url) } },
            search: { showSearch() },
            unreadOnly: articleViewModel.flatMap { viewModel in
                guard viewModel.selection.isStream else { return nil }
                return Binding(
                    get: { viewModel.unreadOnly },
                    set: { _ in Task { await viewModel.toggleUnreadFilter() } }
                )
            },
            // The endpoint is account-wide, so the command follows the
            // article list's rule of offering this from All Articles only.
            markAllRead: feedSelection == .all && articleViewModel != nil
                ? { showingMarkAllReadConfirmation = true }
                : nil
        )
    }

    private func markAllRead() {
        Task { await markAllReadAndRefreshCounts() }
    }

    private var alertBinding: Binding<Bool> {
        Binding(
            get: { opml.alert != nil },
            set: { if !$0 { opml.alert = nil } }
        )
    }
    #else
    /// iOS has no menu bar, so the window needs no command wiring.
    private func menuBarSupport<Content: View>(_ content: Content) -> Content {
        content
    }
    #endif
}

#Preview {
    SplitRootView()
        .environmentObject(AuthManager())
}
