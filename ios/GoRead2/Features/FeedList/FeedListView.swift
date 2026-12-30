import SwiftUI
import UniformTypeIdentifiers

/// The app's primary navigation screen: the user's subscribed feeds with
/// unread counts, plus add, delete, and manual refresh. On iPhone the rows
/// are navigation links that push an article list, and the merged stream has
/// its own tab; on iPad and Mac, where `sidebarSelection` is provided, the
/// rows drive the split view's sidebar selection instead, and All Articles,
/// Starred, and Search rows stand in for the other tabs.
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
    #if os(iOS)
    /// The import buttons. Macs import from the File menu instead.
    @StateObject private var opml = OPMLActionModel()
    #endif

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
        #if os(iOS)
        .background(opmlImporter)
        .onChange(of: opml.alert?.id) { _ in
            guard let message = opml.alert?.message else { return }
            UIAccessibility.post(notification: .announcement, argument: message)
        }
        #endif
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
            #if os(iOS)
            opml.onSessionExpired = { authManager.sessionExpired() }
            #endif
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
            VStack(spacing: 0) {
                if viewModel.isShowingStaleData {
                    OfflineBanner(fetchedAt: viewModel.fetchedAt, isOffline: viewModel.isOffline)
                }
                #if os(iOS)
                importNotice
                #endif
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
            row(for: .starred) {
                Label("Starred", systemImage: "star")
            }
            row(for: .search) {
                Label("Search", systemImage: "magnifyingglass")
            }
        }

        Section(sidebarSelection == nil ? feedCount : "Subscriptions") {
            ForEach(viewModel.feeds) { feed in
                row(for: .feed(feed)) {
                    FeedRow(feed: feed)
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

        #if os(iOS)
        if sidebarSelection == nil {
            Section {
                importButton
            }
        }
        #endif
    }

    private var feedCount: String {
        viewModel.feeds.count == 1 ? "1 feed" : "\(viewModel.feeds.count) feeds"
    }

    #if os(iOS)
    private var importButton: some View {
        Button("Import OPML…") { opml.beginImport() }
            .disabled(viewModel.isOffline || opml.isBusy)
    }

    /// The last import's outcome, pinned above the feeds until it is
    /// dismissed: the import may have started from the welcome screen, which
    /// goes away once feeds load, or from below a long list. An alert would
    /// be lost when the import finishes while the file picker is still
    /// closing.
    @ViewBuilder
    private var importNotice: some View {
        if let result = opml.alert {
            HStack(spacing: 8) {
                Text(result.message)
                    .font(.footnote)
                    .fixedSize(horizontal: false, vertical: true)
                    .frame(maxWidth: .infinity, alignment: .leading)
                Button {
                    withAnimation { opml.alert = nil }
                } label: {
                    Label("Dismiss", systemImage: "xmark")
                        .labelStyle(.iconOnly)
                        .frame(minWidth: 44, minHeight: 44)
                        .contentShape(Rectangle())
                }
                .buttonStyle(.borderless)
            }
            .padding(.leading)
            .padding(.vertical, 4)
            // Stops at the notice's own edge, or it would blur the large title.
            .background(.bar, ignoresSafeAreaEdges: .horizontal)
        }
    }

    /// Carries the import's file picker, apart from the view's own sheets.
    private var opmlImporter: some View {
        Color.clear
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
    #endif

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
                #if os(iOS)
                importButton
                    .padding(.top, 8)
                if let result = opml.alert {
                    Text(result.message)
                        .font(.footnote)
                        .foregroundStyle(.secondary)
                        .multilineTextAlignment(.center)
                        .padding(.horizontal)
                }
                #endif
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

/// One feed in the list: its icon, title, and when it last had new
/// articles. The unread count is the row's badge.
private struct FeedRow: View {
    let feed: Feed

    @AppStorage(PreferenceKey.density) private var density = ListDensity.comfortable

    #if os(macOS)
    private let titleFont = Font.body
    #else
    private let titleFont = Font.subheadline.weight(.semibold)
    #endif

    var body: some View {
        HStack(spacing: 12) {
            FeedIcon(feed: feed)
            VStack(alignment: .leading, spacing: 2) {
                Text(feed.title)
                    .font(titleFont)
                    .lineLimit(1)
                if density == .comfortable, let lastUpdated = feed.lastUpdated {
                    Text("Updated \(lastUpdated.relativeAge())")
                        .font(.caption)
                        .foregroundStyle(.secondary)
                        .lineLimit(1)
                }
            }
        }
        .padding(.vertical, 2)
    }
}

#Preview {
    NavigationStack {
        FeedListView(viewModel: FeedListViewModel())
            .environmentObject(AuthManager())
    }
}
