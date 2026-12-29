import SwiftUI

/// Paginated article list for one feed or the merged "All Articles" stream:
/// infinite scroll via cursor pagination, an All/Unread control above the
/// rows, and pull-to-refresh. Also lists starred articles and title search
/// results, without the control. Opening an article marks it read immediately. Rows offer
/// star (leading) and mark read/unread (trailing) swipe actions, and the
/// All Articles list carries a mark-all-read toolbar button (the endpoint is
/// account-wide, so per-feed lists do not offer it).
///
/// When the server cannot be reached, a cached list stays on screen under a
/// banner giving the time it was fetched, and the actions that need the
/// server are disabled until a connection returns.
///
/// On iPhone the rows are navigation links that push the reader; on iPad,
/// where `selectedArticleID` is provided, the rows drive the split view's
/// article selection instead, and the first unread article is pre-selected
/// once the initial load completes.
struct ArticleListView: View {
    @EnvironmentObject private var authManager: AuthManager
    @ObservedObject var viewModel: ArticleListViewModel
    let selection: FeedSelection
    /// Replaces the selection's own title.
    var title: String?
    var selectedArticleID: Binding<Int?>?
    /// Replaces the default pull-to-refresh (re-querying this list). The
    /// iPad split view passes an action that refreshes every pane at once.
    var refreshAction: (() async -> Void)?
    /// Replaces the default mark-all-read (updating this list only). The
    /// iPad split view passes an action that also refreshes the sidebar's
    /// unread badges.
    var markAllReadAction: (() async -> Void)?
    /// Replaces the New Articles button's default action (updating this list
    /// only). The split view passes one that also opens the first of them.
    var showNewArticlesAction: (() -> Void)?
    /// Called after the first load of a list that a launch reopened with an
    /// article selected.
    var onReopened: (() -> Void)?

    @State private var showMarkAllReadConfirmation = false
    /// Where the visible part of the list starts, in global coordinates.
    @State private var listTop: CGFloat = 0
    /// True while a launch scrolls the list to where the user left it.
    @State private var isReturningToPlace = false
    @AppStorage(PreferenceKey.accent) private var accent = AccentChoice.blue
    @AppStorage(PreferenceKey.marksReadOnScroll) private var marksReadOnScroll = false
    @Environment(\.scenePhase) private var scenePhase

    var body: some View {
        Group {
            if !viewModel.isReady {
                ProgressView()
            } else if viewModel.articles.isEmpty, viewModel.loadFailed {
                loadFailedState
            } else if viewModel.articles.isEmpty,
                      !viewModel.hasMorePages || viewModel.isOffline || viewModel.isPagingPaused {
                emptyState
            } else {
                articleList
            }
        }
        .frame(maxWidth: .infinity, maxHeight: .infinity)
        // Outside the states above, so the control stays put while a filter
        // loads and is there to switch back from an empty list.
        .safeAreaInset(edge: .top, spacing: 0) {
            Group {
                if selection.isStream { filterBar } else { Color.clear.frame(height: 0) }
            }
            .background { listTopReader }
        }
        .navigationTitle(title ?? selection.title)
        .inlineNavigationTitle()
        .toolbar {
            ToolbarItemGroup(placement: .primaryAction) {
                if case .all = selection {
                    Button {
                        showMarkAllReadConfirmation = true
                    } label: {
                        Label("Mark All Read", systemImage: "checkmark.circle")
                    }
                    .disabled(viewModel.isOffline)
                }
            }
        }
        .confirmationDialog("Mark all articles as read?",
                            isPresented: $showMarkAllReadConfirmation,
                            titleVisibility: .visible) {
            Button("Mark All Read") {
                Task {
                    if let markAllReadAction {
                        await markAllReadAction()
                    } else {
                        await viewModel.markAllRead()
                    }
                }
            }
        }
        .alert("Error", isPresented: errorBinding) {
            Button("OK", role: .cancel) {}
        } message: {
            Text(viewModel.errorMessage ?? "")
        }
        .onChange(of: scenePhase) { phase in
            // The split view makes its own check, to open what it finds.
            guard phase == .active, selectedArticleID == nil else { return }
            Task { await viewModel.checkForNewArticles() }
        }
        .task {
            viewModel.onSessionExpired = { authManager.sessionExpired() }
            // .task re-fires when a pushed reader screen pops; only the
            // first appearance should load, or pagination state would reset
            // mid-scroll. Cached data from the last session does not count
            // as loaded, so it is always revalidated.
            guard !viewModel.hasLoaded else {
                viewModel.removeUnstarred()
                return
            }
            await viewModel.loadFirstIfNeeded()
            // On iPad, pre-select the first unread article so the reader
            // pane isn't empty on launch, matching Mail/News-style split
            // views. iPhone has no selectedArticleID binding, and an
            // existing selection (e.g. restored across a feed re-selection)
            // is left alone. This waits for the server's list rather than
            // using the cached one: opening an article marks it read, and a
            // cached article may since have been read on another device.
            guard selection.isStream, let selectedArticleID else { return }
            if selectedArticleID.wrappedValue == nil {
                selectedArticleID.wrappedValue = viewModel.articles.first(where: { !$0.isRead })?.id
            } else {
                onReopened?()
            }
        }
    }

    private var filterBar: some View {
        Picker("Show", selection: unreadOnlyBinding) {
            Text("All").tag(false)
            Text("Unread").tag(true)
        }
        .pickerStyle(.segmented)
        .labelsHidden()
        .frame(maxWidth: 240)
        .padding(.horizontal)
        .padding(.vertical, 8)
        .frame(maxWidth: .infinity)
        .background(.bar)
    }

    private var listTopReader: some View {
        GeometryReader { proxy in
            let bottom = proxy.frame(in: .global).maxY
            Color.clear
                .onAppear { listTop = bottom }
                .onChange(of: bottom) { listTop = $0 }
        }
    }

    private var unreadOnlyBinding: Binding<Bool> {
        Binding(
            get: { viewModel.unreadOnly },
            set: { unreadOnly in
                guard unreadOnly != viewModel.unreadOnly else { return }
                Task { await viewModel.toggleUnreadFilter() }
            }
        )
    }

    private var articleList: some View {
        ScrollViewReader { proxy in
            Group {
                if let selectedArticleID {
                    // List(selection:) highlights the row on a programmatic
                    // selection change (e.g. the j/k shortcuts in SplitRootView)
                    // but does not scroll to reveal it, so the highlight can
                    // move off-screen while paging. Follow it explicitly.
                    List(selection: selectedArticleID) { articleRows }
                        .onChange(of: selectedArticleID.wrappedValue) { newValue in
                            guard let newValue else { return }
                            withAnimation {
                                proxy.scrollTo(newValue, anchor: .center)
                            }
                        }
                } else {
                    List { articleRows }
                }
            }
            .listStyle(.plain)
            .onUserScroll { LastPlace.shared.noteTouch() }
            .overlay(alignment: .top) {
                if viewModel.hasNewArticles {
                    newArticlesButton {
                        if let showNewArticlesAction { return showNewArticlesAction() }
                        viewModel.showNewArticles()
                        guard let first = viewModel.articles.first?.id else { return }
                        // The list has the new rows only after this update.
                        DispatchQueue.main.async {
                            withAnimation { proxy.scrollTo(first, anchor: .top) }
                        }
                    }
                }
            }
            .safeAreaInset(edge: .top, spacing: 0) {
                if viewModel.isShowingStaleData {
                    OfflineBanner(fetchedAt: viewModel.fetchedAt, isOffline: viewModel.isOffline)
                }
            }
            .refreshable { await refresh() }
            .animation(.default, value: viewModel.hasNewArticles)
            .onAppear {
                guard let top = viewModel.takeTopArticleID() else { return }
                isReturningToPlace = true
                proxy.scrollTo(top, anchor: .top)
                Task {
                    try? await Task.sleep(for: .seconds(0.5))
                    isReturningToPlace = false
                }
            }
        }
    }

    private func newArticlesButton(action: @escaping () -> Void) -> some View {
        Button(action: action) {
            Label(newArticlesTitle, systemImage: "arrow.up")
                .font(.subheadline.weight(.semibold))
        }
        .buttonStyle(.borderedProminent)
        #if os(iOS)
        .buttonBorderShape(.capsule)
        #endif
        .shadow(radius: 4, y: 2)
        .padding(.top, 8)
        .transition(.move(edge: .top).combined(with: .opacity))
    }

    private var newArticlesTitle: String {
        switch viewModel.newArticleCount {
        case 1: return "1 New Article"
        case ArticleListViewModel.pageSize...: return "\(ArticleListViewModel.pageSize)+ New Articles"
        case let count: return "\(count) New Articles"
        }
    }

    private func refresh() async {
        if let refreshAction {
            await refreshAction()
        } else {
            await viewModel.load()
        }
    }

    @ViewBuilder
    private var articleRows: some View {
        ForEach(viewModel.articles) { article in
            row(for: article)
                .background {
                    ScrolledPastReporter(listTop: listTop) { isPast in
                        viewModel.rowMoved(article.id, isOnScreen: !isPast)
                    } onScrolledPast: {
                        // Only the user's scrolling counts: not the return to
                        // a place, nor the layouts iOS tries in the background.
                        if marksReadOnScroll, selection.isStream, scenePhase == .active, !isReturningToPlace {
                            viewModel.markReadThrough(article.id)
                        }
                    }
                }
                .onDisappear { viewModel.rowDisappeared(article.id) }
                .swipeActions(edge: .leading) {
                    Button {
                        Task { await viewModel.toggleStar(article) }
                    } label: {
                        Label(article.isStarred ? "Unstar" : "Star",
                              systemImage: article.isStarred ? "star.slash" : "star")
                    }
                    .tint(.yellow)
                    .disabled(viewModel.isOffline)
                }
                .swipeActions(edge: .trailing) {
                    Button {
                        Task { await viewModel.setRead(article, isRead: !article.isRead) }
                    } label: {
                        Label(article.isRead ? "Mark Unread" : "Mark Read",
                              systemImage: article.isRead ? "circle.fill" : "checkmark.circle")
                    }
                    .tint(accent.color)
                    .disabled(viewModel.isOffline)
                }
        }

        // Offline the next page cannot load, so the row would spin forever.
        if viewModel.hasMorePages, !viewModel.isOffline {
            HStack {
                Spacer()
                if viewModel.isPagingPaused {
                    LookForOlderButton(viewModel: viewModel)
                } else {
                    ProgressView()
                        // Runs again after each page, since a page of search
                        // results can be empty and leave this row on screen.
                        .task(id: viewModel.nextCursor) {
                            await viewModel.loadMore()
                        }
                }
                Spacer()
            }
        }
    }

    @ViewBuilder
    private func row(for article: Article) -> some View {
        if let selectedArticleID {
            ArticleRow(article: article)
                .hidesRowFocusRing()
                .tag(article.id)
                .selectedRowBackground(isSelected: selectedArticleID.wrappedValue == article.id)
        } else {
            NavigationLink(value: article) {
                ArticleRow(article: article)
            }
        }
    }

    @ViewBuilder
    private var emptyState: some View {
        switch selection {
        case .all, .feed:
            // Scrollable so that it can be pulled to refresh.
            GeometryReader { proxy in
                ScrollView {
                    streamEmptyState
                        .frame(maxWidth: .infinity, minHeight: proxy.size.height)
                }
                .refreshable { await refresh() }
            }
        case .starred:
            EmptyStateView(systemImage: "star",
                           title: "No Starred Articles",
                           message: "Star an article to find it here later.")
        case .search where viewModel.searchQuery.isEmpty:
            EmptyStateView(systemImage: "magnifyingglass",
                           title: "Search Articles",
                           message: "Find articles by the words in their titles.")
        case .search:
            EmptyStateView(systemImage: "magnifyingglass",
                           title: "No Results",
                           message: "No article titles match “\(viewModel.searchQuery)”.")
        }
    }

    private var streamEmptyState: some View {
        VStack(spacing: 16) {
            EmptyStateView(systemImage: viewModel.unreadOnly ? "checkmark.circle" : "tray",
                           title: viewModel.unreadOnly ? "All Caught Up!" : "No Articles Yet",
                           message: viewModel.unreadOnly
                               ? "You've read all your articles. Great job! New articles will appear here as they're published."
                               : "This feed doesn't have any articles yet. Check back later for new content.")
            // The control above also switches modes, but it is easy to miss
            // from an empty screen, so the caught-up state offers its own way
            // to reach the read articles.
            if viewModel.unreadOnly {
                Button("View All Articles") {
                    Task { await viewModel.toggleUnreadFilter() }
                }
                LookForOlderButton(viewModel: viewModel)
            }
        }
    }

    /// A failed load with nothing cached for this list, worded like the
    /// feed list's, rather than an empty state that would suggest the list
    /// has no articles.
    private var loadFailedState: some View {
        VStack(spacing: 8) {
            EmptyStateView(systemImage: "wifi.exclamationmark",
                           title: "Couldn't Load Articles",
                           message: "Check the connection and try again.")
            Button("Try Again") {
                Task { await viewModel.load() }
            }
            .buttonStyle(.borderedProminent)
        }
    }

    private var errorBinding: Binding<Bool> {
        Binding(
            get: { viewModel.errorMessage != nil },
            set: { if !$0 { viewModel.errorMessage = nil } }
        )
    }
}

/// Continues an unread-only list past the read articles where it paused, or
/// nothing when the list has not paused.
struct LookForOlderButton: View {
    @ObservedObject var viewModel: ArticleListViewModel

    var body: some View {
        if viewModel.isLookingForOlder {
            ProgressView()
        } else if viewModel.isPagingPaused, viewModel.hasMorePages, !viewModel.isOffline {
            Button("Look for Older Articles") {
                Task { await viewModel.lookForOlder() }
            }
            .buttonStyle(.borderless)
        }
    }
}

/// iPhone wrapper for an article list: keeps the view model for the screen's
/// lifetime and hosts the reader's push destination. A pushed list makes its
/// own view model; the Today tab passes the one its root view holds. It keeps the
/// feed list underneath current without that list refetching when it
/// reappears: read-state changes are reported through `onUnreadCountChange`,
/// and pull-to-refresh and Mark All Read end with `refreshUnreadCounts`.
struct ArticleListScreen: View {
    @StateObject private var viewModel: ArticleListViewModel

    private let selection: FeedSelection
    private let title: String?
    private let onUnreadCountChange: (_ feedID: Int, _ delta: Int) -> Void
    private let refreshUnreadCounts: () async -> Void

    init(selection: FeedSelection,
         title: String? = nil,
         viewModel: ArticleListViewModel? = nil,
         onUnreadCountChange: @escaping (_ feedID: Int, _ delta: Int) -> Void = { _, _ in },
         refreshUnreadCounts: @escaping () async -> Void = {}) {
        self.selection = selection
        self.title = title
        self.onUnreadCountChange = onUnreadCountChange
        self.refreshUnreadCounts = refreshUnreadCounts
        _viewModel = StateObject(wrappedValue: viewModel ?? ArticleListViewModel(selection: selection))
    }

    var body: some View {
        ArticleListView(viewModel: viewModel,
                        selection: selection,
                        title: title,
                        refreshAction: {
                            await viewModel.load()
                            await refreshUnreadCounts()
                        },
                        markAllReadAction: {
                            await viewModel.markAllRead()
                            await refreshUnreadCounts()
                        })
            .navigationDestination(for: Article.self) { article in
                ArticleReaderScreen(viewModel: viewModel, articleID: article.id)
                    // A launch can open here, before the list appears.
                    .onAppear { viewModel.onUnreadCountChange = onUnreadCountChange }
            }
            .onAppear {
                viewModel.onUnreadCountChange = onUnreadCountChange
            }
    }
}

extension View {
    /// Adds a search field that searches `viewModel` on a pause in typing.
    /// On iOS 17 and macOS 14, `isFocused` puts the cursor in the field.
    func articleSearch(_ viewModel: ArticleListViewModel, isFocused: Binding<Bool>? = nil) -> some View {
        modifier(ArticleSearchModifier(viewModel: viewModel, isFocused: isFocused))
    }
}

private struct ArticleSearchModifier: ViewModifier {
    @ObservedObject var viewModel: ArticleListViewModel
    let isFocused: Binding<Bool>?

    #if os(iOS)
    private let placement = SearchFieldPlacement.navigationBarDrawer(displayMode: .always)
    #else
    private let placement = SearchFieldPlacement.automatic
    #endif

    func body(content: Content) -> some View {
        field(content)
            .autocorrectionDisabled()
            .onSubmit(of: .search) { Task { await viewModel.search() } }
            .task(id: viewModel.searchText) {
                // Cancelled by the next keystroke. The search itself is not,
                // so leaving the screen does not lose it.
                guard (try? await Task.sleep(nanoseconds: 400_000_000)) != nil else { return }
                Task { await viewModel.search() }
            }
    }

    @ViewBuilder
    private func field(_ content: Content) -> some View {
        if #available(iOS 17, macOS 14, *), let isFocused {
            content.searchable(text: $viewModel.searchText, isPresented: isFocused,
                               placement: placement, prompt: "Article titles")
        } else {
            content.searchable(text: $viewModel.searchText, placement: placement, prompt: "Article titles")
        }
    }
}

/// Reports whether the row it sits behind is off the top of the list, under
/// the filter bar: when the row appears and on each change. `onScrolledPast`
/// is called only when it moves there.
private struct ScrolledPastReporter: View {
    let listTop: CGFloat
    let onChange: (_ isPast: Bool) -> Void
    let onScrolledPast: () -> Void

    var body: some View {
        GeometryReader { proxy in
            let isPast = proxy.frame(in: .global).maxY < listTop
            Color.clear
                .onAppear { onChange(isPast) }
                .onChange(of: isPast) { isPast in
                    onChange(isPast)
                    if isPast { onScrolledPast() }
                }
        }
    }
}

/// One article in the list: an unread dot beside the feed name and
/// publication date, the title, and the first lines of the description.
private struct ArticleRow: View {
    let article: Article

    @AppStorage(PreferenceKey.accent) private var accent = AccentChoice.blue
    @AppStorage(PreferenceKey.density) private var density = ListDensity.comfortable

    /// Grows with the text it sits beside.
    @ScaledMetric(relativeTo: .caption) private var dotSize: CGFloat = 8

    #if os(macOS)
    // Mac text styles run smaller than their iOS namesakes.
    private let titleFont = Font.headline
    private let previewFont = Font.subheadline
    private let metaFont = Font.subheadline
    // These turn white on the Mac's solid selection highlight.
    private let primaryText = Color.primary
    private let secondaryText = Color.secondary
    #else
    private let titleFont = Font.subheadline
    private let previewFont = Font.footnote
    private let metaFont = Font.caption
    // `.primary` and `.secondary` turn white in a selected row that has
    // keyboard focus, which is unreadable on `selectedRowBackground`.
    private let primaryText = Color(.label)
    private let secondaryText = Color(.label).opacity(0.55)
    #endif

    var body: some View {
        let preview = density == .compact ? "" : article.description.plainTextPreview()

        HStack(alignment: .firstTextBaseline, spacing: 10) {
            Circle()
                .fill(accent.color)
                .frame(width: dotSize, height: dotSize)
                .opacity(article.isRead ? 0 : 1)
                .accessibilityLabel("Unread")
                .accessibilityHidden(article.isRead)

            VStack(alignment: .leading, spacing: 2) {
                HStack(spacing: 4) {
                    if let feedTitle = article.feedTitle, !feedTitle.isEmpty {
                        Text(feedTitle)
                            .lineLimit(1)
                        Text("·")
                            .accessibilityHidden(true)
                    }
                    // Keeps the age right while the list stays open, and
                    // corrects it on returning to the app.
                    TimelineView(.everyMinute) { _ in
                        Text(article.publishedAt.formatted(.relative(presentation: .named)))
                            .lineLimit(1)
                    }
                    .layoutPriority(1)
                    if article.isStarred {
                        Image(systemName: "star.fill")
                            .foregroundStyle(.yellow)
                            .accessibilityLabel("Starred")
                    }
                }
                .font(metaFont)
                .foregroundStyle(secondaryText)

                Text(article.title)
                    .font(titleFont)
                    .fontWeight(article.isRead ? .regular : .semibold)
                    .foregroundStyle(article.isRead ? secondaryText : primaryText)
                    .lineLimit(2)

                if !preview.isEmpty {
                    Text(preview)
                        .font(previewFont)
                        .foregroundStyle(secondaryText)
                        .lineLimit(2)
                }
            }
        }
        .padding(.vertical, density == .compact ? 0 : 4)
        .accessibilityElement(children: .combine)
    }
}

#Preview {
    NavigationStack {
        ArticleListScreen(selection: .all)
            .environmentObject(AuthManager())
    }
}
