import SwiftUI

/// iPhone root: a tab bar with the merged article stream under Today, the
/// subscriptions under Feeds, starred articles, and a title search. Each tab has its own navigation stack, so
/// switching tabs keeps the user's place in both.
///
/// This view loads the feed list, whichever tab is showing. After that the
/// feed list's unread badges follow read-state changes reported by the
/// article lists, and resync with the server on returning to the app, on
/// pull-to-refresh, and after Mark All Read.
struct TabRootView: View {
    private enum Tab: String {
        case today
        case feeds
        case starred
        case search
    }

    @EnvironmentObject private var authManager: AuthManager
    @StateObject private var feedViewModel = FeedListViewModel()
    @StateObject private var todayViewModel = ArticleListViewModel(selection: .all)
    @StateObject private var starredViewModel = ArticleListViewModel(selection: .starred)
    @StateObject private var searchViewModel = ArticleListViewModel(selection: .search)
    @State private var tab = Tab(rawValue: LastPlace.shared.restoredTab ?? "") ?? .today
    @State private var todayPath: [Article] = []
    @State private var starredPath: [Article] = []
    /// A `FeedSelection`, then an `Article`.
    @State private var feedsPath = NavigationPath()
    /// The list of the feed reopened at launch, until the user leaves it.
    @State private var reopenedFeed: ArticleListViewModel?
    /// The subscriptions Today's articles were loaded for, or nil before
    /// the feed list's first load.
    @State private var knownFeedIDs: Set<Int>?
    @Environment(\.scenePhase) private var scenePhase

    var body: some View {
        TabView(selection: $tab) {
            NavigationStack(path: $todayPath) { today }
                .tabItem { Label("Today", systemImage: "house") }
                .tag(Tab.today)

            NavigationStack(path: $feedsPath) { feeds }
                .tabItem { Label("Feeds", systemImage: "list.bullet") }
                .tag(Tab.feeds)

            NavigationStack(path: $starredPath) { articleList(for: .starred, viewModel: starredViewModel) }
                .tabItem { Label("Starred", systemImage: "star") }
                .tag(Tab.starred)

            NavigationStack {
                articleList(for: .search, viewModel: searchViewModel)
                    .articleSearch(searchViewModel)
            }
            .tabItem { Label("Search", systemImage: "magnifyingglass") }
            .tag(Tab.search)
        }
        .onAppear { reopenLastPlace() }
        .onChange(of: tab) { LastPlace.shared.setTab($0.rawValue) }
        .onChange(of: todayPath.isEmpty) { isEmpty in
            if isEmpty { LastPlace.shared.setOpenArticle(nil, in: FeedSelection.all.apiFeedID) }
        }
        .onChange(of: starredPath.isEmpty) { isEmpty in
            if isEmpty { LastPlace.shared.setOpenArticle(nil, in: FeedSelection.starred.apiFeedID) }
        }
        .onChange(of: feedsPath.count) { feedsPathChanged(depth: $0) }
        .task {
            feedViewModel.onSessionExpired = { authManager.sessionExpired() }
            // Makes the first feed's articles visible without an extra tap.
            // An OPML import stays on Feeds, which shows its result.
            feedViewModel.onFirstFeedAdded = { tab = .today }
            await feedViewModel.loadIfNeeded()
        }
        .onChange(of: feedIDs) { feedIDsChanged(to: $0) }
        .onChange(of: feedViewModel.hasLoaded) { _ in
            knownFeedIDs = feedIDs
            // A brand-new account starts on the feed list's welcome screen.
            if hasNoFeeds { tab = .feeds }
        }
        .onChange(of: scenePhase) { phase in
            if phase != .active { LastPlace.shared.save() }
            // Picks up reads made on other devices and corrects any drift in
            // the locally adjusted counts.
            guard phase == .active, feedViewModel.hasLoaded else { return }
            Task {
                let oldCount = feedViewModel.totalUnread
                await feedViewModel.refreshUnreadCounts()
                await todayViewModel.checkForNewArticles(unreadCount: feedViewModel.totalUnread, oldCount: oldCount)
            }
        }
    }

    @ViewBuilder
    private var today: some View {
        if hasNoFeeds {
            VStack(spacing: 8) {
                EmptyStateView(systemImage: "tray",
                               title: "No Feeds Yet",
                               message: "Articles from the feeds you add appear here.")
                Button("Go to Feeds") { tab = .feeds }
                    .buttonStyle(.borderedProminent)
            }
            .navigationTitle("Today")
            .inlineNavigationTitle()
        } else {
            articleList(for: .all, title: "Today", viewModel: todayViewModel)
        }
    }

    private var feeds: some View {
        FeedListView(viewModel: feedViewModel)
            .navigationDestination(for: FeedSelection.self) { selection in
                articleList(for: selection, viewModel: reopenedFeed?.selection == selection ? reopenedFeed : nil)
                    .onAppear { LastPlace.shared.setList(selection.apiFeedID) }
            }
    }

    /// Puts back the screens that were open when the app was last used. The
    /// tab is already right.
    private func reopenLastPlace() {
        if let article = todayViewModel.articleToReopen { todayPath = [article] }
        if let article = starredViewModel.articleToReopen { starredPath = [article] }
        guard feedsPath.isEmpty,
              let list = LastPlace.shared.restoredList,
              let feed = feedViewModel.feeds.first(where: { String($0.id) == list }) else { return }
        let viewModel = ArticleListViewModel(selection: .feed(feed))
        reopenedFeed = viewModel
        feedsPath.append(FeedSelection.feed(feed))
        if let article = viewModel.articleToReopen { feedsPath.append(article) }
    }

    private func feedsPathChanged(depth: Int) {
        guard let list = LastPlace.shared.openList else { return }
        if depth < 2 { LastPlace.shared.setOpenArticle(nil, in: list) }
        if depth < 1 {
            LastPlace.shared.setList(nil)
            reopenedFeed = nil
        }
    }

    private func articleList(for selection: FeedSelection,
                             title: String? = nil,
                             viewModel: ArticleListViewModel? = nil) -> some View {
        ArticleListScreen(
            selection: selection,
            title: title,
            viewModel: viewModel,
            onUnreadCountChange: { [feedViewModel] feedID, delta in
                feedViewModel.adjustUnreadCount(feedID: feedID, by: delta)
            },
            refreshUnreadCounts: { [feedViewModel] in
                await feedViewModel.refreshUnreadCounts()
            })
    }

    private var feedIDs: Set<Int> {
        Set(feedViewModel.feeds.map(\.id))
    }

    /// True once the server has reported an account without subscriptions,
    /// as opposed to a list that has not loaded.
    private var hasNoFeeds: Bool {
        feedViewModel.hasLoaded && !feedViewModel.loadFailed && feedViewModel.feeds.isEmpty
    }

    /// Reloads the lists that merge feeds after one is added or removed.
    private func feedIDsChanged(to feedIDs: Set<Int>) {
        guard let knownFeedIDs, knownFeedIDs != feedIDs else { return }
        self.knownFeedIDs = feedIDs
        Task { await todayViewModel.load() }
        for viewModel in [starredViewModel, searchViewModel] where viewModel.hasLoaded {
            Task { await viewModel.load() }
        }
    }
}

#Preview {
    TabRootView()
        .environmentObject(AuthManager())
}
