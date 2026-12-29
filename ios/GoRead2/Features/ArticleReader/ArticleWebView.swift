import Combine
import SwiftUI
import WebKit

/// WKWebView wrapper that renders one article's HTML inside a stylesheet
/// matching the web app's reading typography, with automatic Dark Mode via
/// prefers-color-scheme. Tapped links are handed to `onLinkTap` instead of
/// navigating in place. Horizontal swipes report an offset (-1 for a right
/// swipe, +1 for a left swipe) through `onSwipe` so the reader can move
/// between articles. Swipe navigation is an iOS gesture; on macOS the same
/// moves are keyboard and menu commands.
///
/// iOS ends the web view's separate process freely while the app is in the
/// background, and the whole app after that. Either way the page comes back
/// at the point in the text where the user left it.
struct ArticleWebView: PlatformViewRepresentable {
    let article: Article
    /// True while the article's full content is empty but still expected to
    /// arrive; renders shimmer lines in place of the body rather than the
    /// truncated description.
    var showsContentPlaceholder = false
    /// When false, the page is not allowed to request images at all.
    var showsImages = true
    /// CSS custom properties for the reader's text size and link colors.
    var style = ""
    let onLinkTap: (URL) -> Void
    var onSwipe: ((Int) -> Void)?

    /// What the web view last rendered; a reload happens only when this
    /// changes, so the content fills in when a lazy fetch completes but
    /// unrelated state changes leave the scroll position alone.
    struct PageState: Equatable {
        let articleID: Int
        let hasContent: Bool
        let showsPlaceholder: Bool
        let showsImages: Bool
    }

    private func makeWebView(context: Context) -> WKWebView {
        // Feed content is untrusted. The server sanitizes it, and the page
        // template needs no script, so JavaScript stays off as a second line
        // of defence against script-driven navigation.
        let configuration = WKWebViewConfiguration()
        configuration.defaultWebpagePreferences.allowsContentJavaScript = false
        let webView = WKWebView(frame: .zero, configuration: configuration)
        webView.navigationDelegate = context.coordinator
        webView.uiDelegate = context.coordinator
        #if os(iOS)
        context.coordinator.followScrolling(of: webView)
        #endif
        // A transparent web view lets the SwiftUI window background show
        // through, avoiding a white flash in Dark Mode while HTML loads.
        #if os(iOS)
        webView.isOpaque = false
        webView.backgroundColor = .clear
        webView.scrollView.backgroundColor = .clear
        #else
        webView.underPageBackgroundColor = .clear
        return webView
        #endif

        #if os(iOS)
        let nextSwipe = UISwipeGestureRecognizer(
            target: context.coordinator, action: #selector(Coordinator.didSwipeToNext))
        nextSwipe.direction = .left
        nextSwipe.delegate = context.coordinator
        webView.addGestureRecognizer(nextSwipe)

        let previousSwipe = UISwipeGestureRecognizer(
            target: context.coordinator, action: #selector(Coordinator.didSwipeToPrevious))
        previousSwipe.direction = .right
        previousSwipe.delegate = context.coordinator
        webView.addGestureRecognizer(previousSwipe)

        return webView
        #endif
    }

    private func updateWebView(_ webView: WKWebView, context: Context) {
        context.coordinator.onLinkTap = onLinkTap
        context.coordinator.onSwipe = onSwipe
        if context.coordinator.style != style {
            // Applied in place: a reload would lose the scroll position.
            context.coordinator.style = style
            context.coordinator.applyStyle(to: webView)
        }
        let state = PageState(articleID: article.id,
                              hasContent: !article.content.isEmpty,
                              showsPlaceholder: showsContentPlaceholder,
                              showsImages: showsImages)
        guard context.coordinator.loadedPage != state else { return }
        let isSameArticle = context.coordinator.loadedPage?.articleID == article.id
        context.coordinator.loadedPage = state
        #if os(iOS)
        if !isSameArticle { context.coordinator.pendingOffset = nil }
        if state.hasContent, let offset = LastPlace.shared.takeReaderOffset(articleID: article.id) {
            context.coordinator.pendingOffset = offset
        }
        #endif
        // The article URL as base resolves relative image and link paths in
        // feed content.
        context.coordinator.load(Self.page(for: article,
                                           showsContentPlaceholder: showsContentPlaceholder,
                                           showsImages: showsImages,
                                           style: style),
                                 baseURL: URL(string: article.url),
                                 in: webView)
        #if os(iOS)
        if !isSameArticle {
            webView.scrollView.setContentOffset(.zero, animated: false)
        }
        #else
        // macOS has no scroll view to reset; reloading the document already
        // starts the new article at the top.
        _ = isSameArticle
        #endif
    }

    #if os(iOS)
    func makeUIView(context: Context) -> WKWebView { makeWebView(context: context) }

    func updateUIView(_ webView: WKWebView, context: Context) {
        updateWebView(webView, context: context)
    }
    #else
    func makeNSView(context: Context) -> WKWebView { makeWebView(context: context) }

    func updateNSView(_ webView: WKWebView, context: Context) {
        updateWebView(webView, context: context)
    }
    #endif

    func makeCoordinator() -> Coordinator {
        Coordinator(onLinkTap: onLinkTap)
    }

    final class Coordinator: NSObject, WKNavigationDelegate, WKUIDelegate {
        var onLinkTap: (URL) -> Void
        var onSwipe: ((Int) -> Void)?
        var loadedPage: PageState?
        var style = ""
        /// The navigation started by the latest `loadHTMLString`, held until
        /// it finishes or fails. While it is set, main-frame navigations are
        /// treated as that load; afterwards none are allowed.
        var pageNavigation: WKNavigation?
        private var page: (html: String, baseURL: URL?)?
        /// Reloads left for this page after its process ends, so that one
        /// which crashes the process every time is given up on.
        private var reloadsLeft = 0

        #if os(iOS)
        /// Where to scroll once the page loading now is long enough, until
        /// it has settled there or the user scrolls.
        var pendingOffset: CGFloat?
        private var hasCommitted = false
        /// Where the page was when the app last left the foreground. The
        /// scroll view's own position does not survive the process.
        private var lastOffset: CGFloat?
        private var resignObserver: AnyCancellable?
        private var sizeObserver: NSKeyValueObservation?
        #endif

        init(onLinkTap: @escaping (URL) -> Void) {
            self.onLinkTap = onLinkTap
        }

        func load(_ html: String, baseURL: URL?, in webView: WKWebView) {
            page = (html, baseURL)
            reloadsLeft = 3
            startLoading(in: webView)
        }

        private func startLoading(in webView: WKWebView) {
            guard let page else { return }
            #if os(iOS)
            hasCommitted = false
            #endif
            pageNavigation = webView.loadHTMLString(page.html, baseURL: page.baseURL)
        }

        /// The process that draws the page has gone, which leaves the view
        /// blank until the page loads again.
        func webViewWebContentProcessDidTerminate(_ webView: WKWebView) {
            guard reloadsLeft > 0 else { return }
            reloadsLeft -= 1
            #if os(iOS)
            pendingOffset = lastOffset
            #endif
            startLoading(in: webView)
        }

        /// Replaces the page's custom properties. The app may run script in
        /// the page even though the page's own is disabled.
        func applyStyle(to webView: WKWebView) {
            webView.evaluateJavaScript("document.documentElement.style.cssText = '\(style)'")
        }

        func webView(_ webView: WKWebView,
                     decidePolicyFor navigationAction: WKNavigationAction,
                     decisionHandler: @escaping (WKNavigationActionPolicy) -> Void) {
            // Subframe loads render in place.
            if navigationAction.targetFrame?.isMainFrame == false {
                decisionHandler(.allow)
                return
            }
            // Main-frame link taps leave the reader.
            if navigationAction.navigationType == .linkActivated {
                decisionHandler(.cancel)
                if let url = navigationAction.request.url {
                    onLinkTap(url)
                }
                return
            }
            // The page this view loads is the only other main-frame
            // navigation allowed. Once it has loaded, feed content cannot
            // redirect the reader through meta refresh, form submission, or
            // history.
            decisionHandler(pageNavigation != nil ? .allow : .cancel)
        }

        func webView(_ webView: WKWebView, didFinish navigation: WKNavigation!) {
            // Covers a change made while the page was loading.
            applyStyle(to: webView)
            #if os(iOS)
            if navigation === pageNavigation { settlePendingOffset(of: webView.scrollView) }
            #endif
            endPageNavigation(navigation)
        }

        func webView(_ webView: WKWebView, didFail navigation: WKNavigation!, withError error: Error) {
            endPageNavigation(navigation)
        }

        func webView(_ webView: WKWebView,
                     didFailProvisionalNavigation navigation: WKNavigation!,
                     withError error: Error) {
            endPageNavigation(navigation)
        }

        #if os(iOS)
        func webView(_ webView: WKWebView, didCommit navigation: WKNavigation!) {
            hasCommitted = navigation === pageNavigation
        }

        // MARK: Scroll position

        /// Records the position whenever the app leaves the foreground, and
        /// watches the page grow while there is a position to return to.
        func followScrolling(of webView: WKWebView) {
            resignObserver = NotificationCenter.default
                .publisher(for: UIApplication.willResignActiveNotification)
                .sink { [weak self, weak webView] _ in
                    guard let self, let webView else { return }
                    self.recordOffset(of: webView.scrollView)
                }
            webView.scrollView.panGestureRecognizer.addTarget(self, action: #selector(didPan))
            sizeObserver = webView.scrollView.observe(\.contentSize) { [weak self] scrollView, _ in
                MainActor.assumeIsolated { self?.applyPendingOffset(to: scrollView) }
            }
        }

        private func recordOffset(of scrollView: UIScrollView) {
            guard let loadedPage, loadedPage.hasContent, pendingOffset == nil else { return }
            let offset = scrollView.contentOffset.y + scrollView.adjustedContentInset.top
            lastOffset = offset
            reloadsLeft = 3
            // The last half screen is often links and credits, so reaching it
            // counts as the end.
            let visible = scrollView.bounds.inset(by: scrollView.adjustedContentInset).height
            let remaining = scrollView.contentSize.height - offset - visible
            LastPlace.shared.setReaderOffset(offset,
                                             isPartway: offset > 40 && remaining > visible / 2,
                                             articleID: loadedPage.articleID)
            LastPlace.shared.save()
        }

        @objc private func didPan() {
            pendingOffset = nil
            LastPlace.shared.noteTouch()
        }

        /// Runs as the page grows, so that it is in place as soon as there is
        /// enough text, and holds it there while images load.
        private func applyPendingOffset(to scrollView: UIScrollView) {
            guard hasCommitted, let offset = pendingOffset, offset > 0 else { return }
            let insets = scrollView.adjustedContentInset
            let end = scrollView.contentSize.height + insets.bottom - scrollView.bounds.height
            guard offset - insets.top <= end + 1 else { return }
            scrollView.contentOffset.y = offset - insets.top
        }

        /// The scroll view learns the page's final height only some time
        /// after the page reports that it has loaded.
        private func settlePendingOffset(of scrollView: UIScrollView) {
            applyPendingOffset(to: scrollView)
            let navigation = pageNavigation
            Task { @MainActor [weak self, weak scrollView] in
                try? await Task.sleep(for: .seconds(1))
                guard let self, let scrollView, self.pageNavigation == nil || self.pageNavigation === navigation else { return }
                self.applyPendingOffset(to: scrollView)
                self.pendingOffset = nil
            }
        }
        #endif

        /// A superseded load reports its cancellation here too; only the
        /// latest load's completion closes the window.
        private func endPageNavigation(_ navigation: WKNavigation?) {
            if navigation === pageNavigation {
                pageNavigation = nil
            }
        }

        // target="_blank" links ask for a new web view; open them the same
        // way as ordinary link taps instead.
        func webView(_ webView: WKWebView,
                     createWebViewWith configuration: WKWebViewConfiguration,
                     for navigationAction: WKNavigationAction,
                     windowFeatures: WKWindowFeatures) -> WKWebView? {
            if let url = navigationAction.request.url {
                onLinkTap(url)
            }
            return nil
        }
    }

    // MARK: - HTML template

    /// Wraps the article in a full page: title, meta line (feed, author,
    /// date), and the feed-provided content HTML. While the full content is
    /// loading, shimmer lines stand in for the body, matching the web app's
    /// article skeleton.
    static func page(for article: Article, showsContentPlaceholder: Bool = false,
                     showsImages: Bool = true,
                     style: String = "") -> String {
        var meta = [String]()
        if let feedTitle = article.feedTitle, !feedTitle.isEmpty {
            meta.append(escape(feedTitle))
        }
        if !article.author.isEmpty {
            meta.append(escape(article.author))
        }
        meta.append(escape(article.publishedAt.formatted(date: .abbreviated, time: .shortened)))

        let body: String
        if !article.content.isEmpty {
            body = article.content
        } else if showsContentPlaceholder {
            body = skeletonBody
        } else {
            body = article.description
        }

        return """
        <!DOCTYPE html>
        <html style="\(style)">
        <head>
        <meta charset="utf-8">
        <meta name="viewport" content="width=device-width, initial-scale=1">
        \(showsImages ? "" : noImagesHead)
        <style>\(stylesheet)</style>
        </head>
        <body>
        <main>
        <h1 class="title">\(escape(article.title))</h1>
        <div class="meta">\(meta.joined(separator: " · "))</div>
        <div class="content">\(body)</div>
        </main>
        </body>
        </html>
        """
    }

    /// The policy stops the requests, so nothing is downloaded and no
    /// tracking pixel is reached; the style removes the empty boxes.
    private static let noImagesHead = """
    <meta http-equiv="Content-Security-Policy" content="img-src 'none'">
    <style>img, picture { display: none !important; }</style>
    """

    /// Mirrors the web app's .article-content rules (styles.css), with the
    /// system font standing in for Inter and a prefers-color-scheme block for
    /// Dark Mode. The `-apple-system-body` font keyword makes the base size
    /// track the Dynamic Type setting, so every other size is relative (em).
    /// The reader's own text size multiplies that base.
    private static let stylesheet = """
    :root { color-scheme: light dark; }
    body {
        font: -apple-system-body;
        margin: 0;
        padding: 20px;
        line-height: 1.6;
        color: #3c4043;
        background: transparent;
        -webkit-text-size-adjust: 100%;
        overflow-wrap: break-word;
    }
    main { font-size: calc(var(--text-scale, 1) * 1em); }
    h1.title {
        font-size: 1.5em;
        font-weight: 600;
        line-height: 1.3;
        color: #202124;
        margin: 0 0 12px;
    }
    .meta {
        font-size: 0.82em;
        color: #5f6368;
        margin-bottom: 20px;
        padding-bottom: 16px;
        border-bottom: 1px solid #e1e5e9;
    }
    .content { line-height: 1.7; }
    .content p { margin: 0 0 16px; }
    img, video, iframe { max-width: 100%; height: auto; }
    img { margin: 16px 0; }
    a { color: var(--link-light, #1a73e8); text-decoration: none; }
    ul, ol { margin: 16px 0; padding-left: 32px; }
    li { margin-bottom: 8px; }
    blockquote {
        margin: 16px 0;
        padding-left: 12px;
        border-left: 3px solid #e1e5e9;
        color: #5f6368;
    }
    pre {
        overflow-x: auto;
        padding: 12px;
        background: rgba(128, 128, 128, 0.1);
        border-radius: 6px;
    }
    code { font-family: ui-monospace, monospace; font-size: 0.88em; }
    figure { margin: 16px 0; }
    @keyframes skeleton-shimmer {
        0% { background-position: -200% 0; }
        100% { background-position: 200% 0; }
    }
    .skeleton-line {
        height: 0.85em;
        margin-bottom: 12px;
        border-radius: 4px;
        background: linear-gradient(90deg, #e1e5e9 25%, #f0f2f4 50%, #e1e5e9 75%);
        background-size: 200% 100%;
        animation: skeleton-shimmer 1.5s ease-in-out infinite;
    }
    @media (prefers-color-scheme: dark) {
        body { color: #e8eaed; }
        h1.title { color: #f1f3f4; }
        .meta { color: #9aa0a6; border-color: #3c4043; }
        a { color: var(--link-dark, #8ab4f8); }
        blockquote { border-color: #3c4043; color: #9aa0a6; }
        .skeleton-line {
            background: linear-gradient(90deg, #3c4043 25%, #494d51 50%, #3c4043 75%);
            background-size: 200% 100%;
        }
    }
    """

    /// Body stand-in while the full content loads: shimmer lines with the
    /// same widths as the web app's article skeleton.
    private static let skeletonBody = [100, 95, 88, 100, 72, 96, 84, 100, 91, 78]
        .map { #"<div class="skeleton-line" style="width: \#($0)%"></div>"# }
        .joined()

    private static func escape(_ text: String) -> String {
        text.replacingOccurrences(of: "&", with: "&amp;")
            .replacingOccurrences(of: "<", with: "&lt;")
            .replacingOccurrences(of: ">", with: "&gt;")
    }
}

#if os(iOS)
extension ArticleWebView.Coordinator: UIGestureRecognizerDelegate {
    @objc func didSwipeToNext() { onSwipe?(1) }
    @objc func didSwipeToPrevious() { onSwipe?(-1) }

    // The scroll view's pan recognizer would otherwise claim every touch
    // and the swipes would never fire.
    func gestureRecognizer(_ gestureRecognizer: UIGestureRecognizer,
                           shouldRecognizeSimultaneouslyWith
                           otherGestureRecognizer: UIGestureRecognizer) -> Bool {
        true
    }

    // Touches starting at the leading edge belong to the navigation
    // controller's interactive pop; the previous-article swipe must not
    // race it.
    func gestureRecognizer(_ gestureRecognizer: UIGestureRecognizer,
                           shouldReceive touch: UITouch) -> Bool {
        guard let swipe = gestureRecognizer as? UISwipeGestureRecognizer,
              swipe.direction == .right,
              let window = touch.window else { return true }
        return touch.location(in: window).x > 44
    }
}
#endif
