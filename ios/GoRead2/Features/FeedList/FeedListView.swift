import SwiftUI

/// The app's primary navigation screen: the user's subscribed feeds with
/// unread counts, plus add, delete, and manual refresh. On iPhone the rows
/// are navigation links that push an article list, and the merged stream has
/// its own tab; on iPad and Mac, where `sidebarSelection` is provided, the
/// rows drive the split view's sidebar selection instead and an All Articles
/// row opens the merged stream.
///
/// When the server cannot be reached, cached feeds and counts stay on
/// screen under the same banner the article lists show, giving the time
/// they were fetched.
struct FeedListView: View {
    @EnvironmentObject private var authManager: AuthManager
    @ObservedObject var viewModel: FeedListViewModel
    var sidebarSelection: Binding<FeedSelection?>?
    /// Replaces the default pull-to-refresh (refreshing feeds and counts).
    /// The iPad split view passes an action that refreshes every pane at
    /// once.
    var refreshAction: (() async -> Void)?

    @State private var showingAddFeed = false
    @State private var showingSettings = false

    var body: some View {
        Group {
            if !viewModel.isReady {
                ProgressView()
            } else if viewModel.feeds.isEmpty {
                emptyState
            } else {
                feedList
            }
        }
        .navigationTitle("Feeds")
        .toolbar {
            ToolbarItem(placement: .primaryAction) {
                Button {
                    showingAddFeed = true
                } label: {
                    Label("Add Feed", systemImage: "plus")
                }
            }
            #if os(iOS)
            ToolbarItem(placement: .secondaryAction) {
                Button {
                    showingSettings = true
                } label: {
                    Label("Settings", systemImage: "gear")
                }
            }
            #endif
        }
        .settingsSheet(isPresented: $showingSettings)
        .sheet(isPresented: $showingAddFeed) {
            AddFeedView { url in
                try await viewModel.addFeed(url: url)
            }
        }
        .alert("Error", isPresented: errorBinding) {
            Button("OK", role: .cancel) {}
        } message: {
            Text(viewModel.errorMessage ?? "")
        }
        .task {
            viewModel.onSessionExpired = { authManager.sessionExpired() }
            // .task re-fires when a pushed article list pops; only the first
            // appearance should load. The roots keep the unread counts
            // current after that.
            await viewModel.loadIfNeeded()
        }
    }

    private var feedList: some View {
        Group {
            if let sidebarSelection {
                List(selection: sidebarSelection) { feedRows }
                    .opaqueSidebarBackground()
            } else {
                List { feedRows }
            }
        }
        .safeAreaInset(edge: .top, spacing: 0) {
            if viewModel.isShowingStaleData {
                OfflineBanner(fetchedAt: viewModel.fetchedAt, isOffline: viewModel.isOffline)
            }
        }
        .refreshable {
            if let refreshAction {
                await refreshAction()
            } else {
                await viewModel.refresh()
            }
        }
    }

    @ViewBuilder
    private var feedRows: some View {
        if sidebarSelection != nil {
            row(for: .all) {
                Label("All Articles", systemImage: "tray.full")
                    .badge(viewModel.totalUnread)
            }
        }

        Section("Subscriptions") {
            ForEach(viewModel.feeds) { feed in
                row(for: .feed(feed)) {
                    VStack(alignment: .leading, spacing: 2) {
                        Text(feed.title)
                            .lineLimit(1)
                        if !feed.description.isEmpty {
                            Text(feed.description)
                                .font(.caption)
                                .foregroundStyle(.secondary)
                                .lineLimit(1)
                        }
                    }
                    .badge(viewModel.unreadCount(for: feed))
                }
                .swipeActions(edge: .trailing) {
                    Button(role: .destructive) {
                        Task { await viewModel.delete(feed) }
                    } label: {
                        Label("Unsubscribe", systemImage: "trash")
                    }
                    .disabled(viewModel.isOffline)
                }
            }
        }
    }

    @ViewBuilder
    private func row<Content: View>(for selection: FeedSelection,
                                    @ViewBuilder content: () -> Content) -> some View {
        if sidebarSelection != nil {
            content().tag(selection)
        } else {
            NavigationLink(value: selection, label: content)
        }
    }

    @ViewBuilder
    private var emptyState: some View {
        if viewModel.loadFailed {
            // The signed-in screens appear at launch before the server has
            // answered, so a failed first load lands here. Offer a retry
            // instead of the welcome screen, which would wrongly suggest the
            // account has no feeds.
            VStack(spacing: 8) {
                EmptyStateView(systemImage: "wifi.exclamationmark",
                               title: "Couldn't Load Feeds",
                               message: "Check the connection and try again.")
                Button("Try Again") {
                    Task { await viewModel.load() }
                }
                .buttonStyle(.borderedProminent)
            }
        } else {
            VStack(spacing: 8) {
                EmptyStateView(systemImage: "tray",
                               title: "Welcome to GoRead2!",
                               message: "Get started by adding your first RSS feed. You can add feeds from your favorite blogs, news sites, and more.")
                Button("Add Your First Feed") {
                    showingAddFeed = true
                }
                .buttonStyle(.borderedProminent)
            }
        }
    }

    private var errorBinding: Binding<Bool> {
        Binding(
            get: { viewModel.errorMessage != nil },
            set: { if !$0 { viewModel.errorMessage = nil } }
        )
    }
}

#Preview {
    NavigationStack {
        FeedListView(viewModel: FeedListViewModel())
            .environmentObject(AuthManager())
    }
}
