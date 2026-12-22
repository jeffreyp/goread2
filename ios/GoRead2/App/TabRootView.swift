import SwiftUI

/// iPhone root: a tab bar with the merged article stream under Today and
/// the subscriptions under Feeds. Each tab has its own navigation stack, so
/// switching tabs keeps the user's place in both.
///
/// This view loads the feed list, whichever tab is showing. After that the
/// feed list's unread badges follow read-state changes reported by the
/// article lists, and resync with the server on returning to the app, on
/// pull-to-refresh, and after Mark All Read.
struct TabRootView: View {
    private enum Tab {
        case today
        case feeds
    }

    @EnvironmentObject private var authManager: AuthManager
    @StateObject private var feedViewModel = FeedListViewModel()
    @StateObject private var todayViewModel = ArticleListViewModel(selection: .all)
    @State private var tab = Tab.today
    /// The subscriptions Today's articles were loaded for, or nil before
    /// the feed list's first load.
    @State private var knownFeedIDs: Set<Int>?
    @Environment(\.scenePhase) private var scenePhase

    var body: some View {
        TabView(selection: $tab) {
            NavigationStack { today }
                .tabItem { Label("Today", systemImage: "house") }
                .tag(Tab.today)

            NavigationStack { feeds }
                .tabItem { Label("Feeds", systemImage: "list.bullet") }
                .tag(Tab.feeds)
        }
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
            // Picks up reads made on other devices and corrects any drift in
            // the locally adjusted counts.
            guard phase == .active, feedViewModel.hasLoaded else { return }
            Task { await feedViewModel.refreshUnreadCounts() }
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
                articleList(for: selection)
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

    /// Reloads Today after a feed is added or removed, which changes the
    /// articles it merges.
    private func feedIDsChanged(to feedIDs: Set<Int>) {
        guard let knownFeedIDs, knownFeedIDs != feedIDs else { return }
        self.knownFeedIDs = feedIDs
        Task { await todayViewModel.load() }
    }
}

#Preview {
    TabRootView()
        .environmentObject(AuthManager())
}
