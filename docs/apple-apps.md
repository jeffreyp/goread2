# Apple Apps

GoRead2 ships a native client for iOS, iPadOS, and macOS, a SwiftUI app in `ios/` that consumes the same REST API as the web frontend. The Xcode project is `ios/GoRead2.xcodeproj`, the bundle identifier is `org.jeffreypratt.goread2`, and the deployment targets are iOS 16 and macOS 13.

One target, `GoRead2`, builds for every platform. `SDKROOT` is `auto` and `SUPPORTED_PLATFORMS` lists `iphoneos iphonesimulator macosx`, so the SwiftUI views, `NetworkClient`, and models compile once for all three platforms with no duplicated sources or per-platform target membership. The project uses a filesystem-synchronized root group, so new files under `ios/GoRead2/` join the build automatically.

This guide covers local development and testing on a physical device. Release distribution is covered in the [Apple release guide](apple-releases.md). The native OAuth handoff is described in the [authentication guide](authentication.md#native-client-flow-ios-and-macos).

## Table of Contents

- [Schemes and the API Base URL](#schemes-and-the-api-base-url)
- [App Icon](#app-icon)
- [Building and Running in the Simulator](#building-and-running-in-the-simulator)
- [Building for macOS](#building-for-macos)
- [Platform Differences](#platform-differences)
- [Data Loading](#data-loading)
- [iPhone Tabs](#iphone-tabs)
- [Feed List](#feed-list)
- [Article List](#article-list)
- [Starred and Search](#starred-and-search)
- [Article Reader Actions](#article-reader-actions)
- [Appearance Settings](#appearance-settings)
- [Account Data and Deletion](#account-data-and-deletion)
- [Menu Bar and Keyboard Shortcuts](#menu-bar-and-keyboard-shortcuts)
- [Running on a Physical Device](#running-on-a-physical-device)
- [Free-Account Limitations](#free-account-limitations)
- [Ruby Toolchain for fastlane](#ruby-toolchain-for-fastlane)
- [Release Distribution](#release-distribution)
- [Related Documentation](#related-documentation)

## Schemes and the API Base URL

The backend the app talks to is a build setting, `API_BASE_URL`, exposed to the app through `Info.plist`:

| Scheme | Configuration | `API_BASE_URL` |
|--------|---------------|----------------|
| `GoRead2` | Debug | `http://localhost:8080` |
| `GoRead2-Release` | Release | `https://goreadapp.com` |

The Debug value suits the simulator, where localhost is the Mac running `make dev`. On a physical device localhost is the device itself, so the Debug scheme cannot reach a local backend without changes. When running on a device, either:

- **Use the `GoRead2-Release` scheme** to talk to production. This is the simplest option and exercises the real OAuth flow.
- **Point Debug at the Mac's LAN address**: change the Debug `API_BASE_URL` in the project's build settings to `http://<mac-lan-ip>:8080` and start the dev server with `make dev`. `Info.plist` already sets `NSAllowsLocalNetworking`, so App Transport Security permits the plain-HTTP connection on the local network.

## App Icon

The icons live in `ios/GoRead2/Assets.xcassets/AppIcon.appiconset`. Their source of truth is `ios/AppIcon.svg`, which adapts the web favicon's branding, a white RSS glyph with reading lines on a blue gradient. After editing the SVG, regenerate every PNG on macOS with ImageMagick installed:

```bash
./scripts/generate-app-icons.sh
```

| Files | Platform | Shape |
|-------|----------|-------|
| `AppIcon.png` | iOS and iPadOS | One 1024x1024 image, full bleed and opaque. The system rounds the corners, and App Store Connect rejects an alpha channel. |
| `AppIcon-mac-<pixels>.png` | macOS | Seven sizes from 16 to 1024 pixels, drawn as a rounded rectangle with a clear margin, because older macOS versions show the image exactly as supplied. |

The script renders the SVG with `qlmanage`, which uses WebKit and handles gradients and arc paths that ImageMagick's built-in SVG renderer does not.

## Building and Running in the Simulator

Open `ios/GoRead2.xcodeproj` in Xcode, select the `GoRead2` scheme and a simulator destination, and run. From the command line:

```bash
xcodebuild -project ios/GoRead2.xcodeproj -scheme GoRead2 \
  -destination 'platform=iOS Simulator,name=iPhone 17' \
  CODE_SIGNING_ALLOWED=NO build
```

Simulator builds need no signing identity or Apple account.

## Building for macOS

Select the `My Mac` destination in Xcode and run, or from the command line:

```bash
xcodebuild -project ios/GoRead2.xcodeproj -scheme GoRead2 \
  -destination 'platform=macOS' build
```

The Mac build is a native AppKit-backed SwiftUI app, not Mac Catalyst and not the iPad build running on Apple silicon: `SUPPORTS_MACCATALYST` and `SUPPORTS_MAC_DESIGNED_FOR_IPHONE_IPAD` are both `NO`.

`ios/GoRead2/GoRead2-macOS.entitlements` applies to the macOS SDK only and enables the App Sandbox, outgoing network access, and read/write access to user-selected files for OPML import and export. The hardened runtime is on for both configurations. The shared `Info.plist` registers the `goread2://` URL scheme for the OAuth callback on every platform, and the UIKit-only `INFOPLIST_KEY_UI*` settings are scoped to the iOS SDKs so they stay out of the Mac bundle. The keys behind the iOS background refresh, `BGTaskSchedulerPermittedIdentifiers` and `UIBackgroundModes`, are in the shared file because they are arrays, and macOS ignores them.

## Platform Differences

Shared views carry an `#if os(...)` branch only where platform behaviour genuinely differs. `ios/GoRead2/Components/PlatformCompat.swift` holds the shims for modifiers that exist on one platform, so call sites read the same everywhere.

`GoRead2App` owns the single `AuthManager` and injects it into both scenes. The macOS `Settings` scene is a sibling of the window group rather than a child of `ContentView`, so it cannot inherit the manager from the window's environment; signing out in Settings has to move the same object the main window observes. Signing out or deleting the account from the Settings window also closes it, since the main window has already returned to the login screen. Opened with ⌘, while signed out, the window shows Not Signed In.

| Behaviour | iOS and iPadOS | macOS |
|-----------|----------------|-------|
| Root layout | Three-pane split on iPad, Today and Feeds tabs on iPhone | Always the three-pane split |
| Window size | Managed by the system | Opens at 1200x800, floor 720x480, with column minimums of 180pt (sidebar) and 260pt (article list) |
| Refresh | Pull-to-refresh, or the `r` key on iPad | The `r` key, ⌘R, or File > Refresh Feeds |
| Unread badge | Home Screen icon, once the user allows it | Dock icon, while the app is running |
| Settings | Sheet raised from the feed list toolbar | `Settings` scene in the app menu, under the standard ⌘, shortcut |
| Menu bar | None | File and View commands, described below |
| External links | In-app `SFSafariViewController` sheet | Default browser |
| OPML import | Document picker, from Settings | Open panel, from Settings or File > Import OPML |
| OPML export | Share sheet | Save panel, from Settings or File > Export OPML |
| Account data export | Share sheet | Save panel, from Settings |
| Article web view | `UIViewRepresentable`, with swipe gestures between articles | `NSViewRepresentable`, no swipe gestures |
| OAuth anchor | Key window of the active `UIWindowScene` | `NSApplication.shared.keyWindow` |
| `?client=` value | `ios` | `macos` |

The API calls behind OPML import and export live in `OPMLTransfer`, shared by the settings screen and the Mac File menu. Only the presentation is platform-specific: the `fileExport` modifier in `ios/GoRead2/Components/FileExport.swift` hands any finished download, OPML or account data, to the share sheet or the save panel.

## Data Loading

At launch with a stored session, `AuthManager` shows the signed-in screens in the first frame, without waiting for the server. In the background, `bootstrap()` validates the session with `GET /auth/me`, which also returns the CSRF token, and has `NetworkClient` prefetch the first screen's data: the feed list, the unread counts, and the first page of the article list the app opens on. The view models' first requests for those URLs take over the in-flight responses instead of sending new ones.

Those screens don't wait for the prefetch either. `LaunchCache` (`ios/GoRead2/Persistence/LaunchCache.swift`) keeps the last session's copy of the same three things, and the feed list and article list open on it in their first frame. The view models write every change back, including read, star, and unread-count changes, so the next launch opens on the state the user left. Every article list the user opens, per feed and per filter, and the Starred list are cached the same way: the pages loaded so far, up to about 200 articles, without full article content. The content of each article the reader fetches is kept in its own file, up to the 500 most recently fetched, and the reader reads it from there instead of fetching it again. On iPad and Mac, the reader's automatic selection of the first unread article waits for the server's list: opening an article marks it read, and a cached article may have been read on another device since. The files live under Caches, in a folder per backend host, and are deleted whenever the session ends: on sign-out, on a 401, after account deletion, and at launch without a stored session.

A 401 from the session check or from any other request signs the user out. Any other failure of the check, such as no connection, leaves the session in place: the screens keep any cached data and report the error, and a feed list with nothing cached shows a Couldn't Load Feeds screen with a Try Again button in place of the welcome screen. A mutating request sent before the CSRF token has arrived waits for the session check inside `NetworkClient`, and starts a new check if the earlier one failed. Prefetched responses are discarded when no screen takes them within 30 seconds, when any mutating request is sent, and when the session changes.

### Returning to the Last Place

iOS ends suspended apps to free memory, so returning to the app is often a launch. `LastPlace` (`ios/GoRead2/Persistence/LastPlace.swift`) makes the two look alike. It records the tab or sidebar row, the All/Unread setting, the first row on screen, the open article, and how far that article is scrolled, and the next launch opens there. On Mac, the scroll position inside the article is not kept. A search is not repeated.

All Articles, or a single feed, reopened this way keeps its cached rows in place. The server's answer changes only their read and star state, and new articles wait behind the New Articles button, except when an iPad [goes to them](#new-articles). Any other list opens on its cached copy and then shows the server's. An article that was marked unread and left open stays unread when a launch reopens it.

After 8 hours away, a launch starts at the top of All Articles instead, on the assumption that the user is back for what is new. The place is stored with the launch cache and deleted with it when the session ends.

iOS can also end only the process that draws the reader's page, which leaves it blank. `ArticleWebView` then loads the page again and scrolls to the same point.

### Retries and Returning from the Background

`NetworkClient` retries a GET that fails with a connectivity error twice, after half a second and then one second. Mutating requests are never retried, since the server may already have applied the first attempt.

Connections that were open when iOS suspended the app are often dead when it returns, and a request sent on one of them hangs instead of failing. So when the app goes to the background, `NetworkClient` marks its connection pool as stale. The next request flushes the pool first, and it and every later request open fresh connections. GETs also time out after 15 seconds of silence, instead of URLSession's default of 60. A GET that times out is retried once, after another flush. Mutations keep the 60-second default, since a feed refresh can take a while to answer.

### Offline

The same cache keeps the apps readable without a connection. `ConnectivityMonitor` (`ios/GoRead2/Networking/ConnectivityMonitor.swift`) reports whether the device has a network path. It waits 1.5 seconds before reporting a lost one, since returning from the background or changing networks can drop the path for a moment. A request that fails with `NetworkError.noConnection` also counts as offline until a later request succeeds, since a network path does not prove the server is reachable.

When a list's load fails, its cached data stays on screen. For the feed list that is the feeds and unread counts; for an article list it is the first page. Either one sits under a banner such as "Offline · Last updated 5 minutes ago", giving when the server last returned that data. Local changes such as starring keep that date. With nothing cached, the feed list shows Couldn't Load Feeds and an article list shows Couldn't Load Articles, each with a Try Again button. Failures don't raise an alert while the cached copy is on screen, and neither does a failed refresh of the unread counts, which the user did not ask for.

Offline, the reader shows cached content for articles opened before, and the description for the rest. Opening an article leaves it unread. Star and read toggles, Mark All Read, Unsubscribe, and loading further pages are disabled; nothing is queued to send later. When the network path returns, actions are re-enabled, and lists whose load failed check the server again by themselves, leaving their rows in place.

Marking an article read or unread adjusts the feed list's unread badge locally rather than refetching the counts. Changes to articles published more than 90 days ago leave the badges alone, matching the window the server counts over. The counts resync with the server whenever the app returns to the foreground, after Mark All Read, and on refresh. On iPhone, the feed list loads once, at launch, and does not refetch when a pushed article list pops back to it.

## iPhone Tabs

`ios/GoRead2/App/TabRootView.swift` is the iPhone root. Each tab has its own navigation stack, so switching tabs keeps the user's place in both. The reader hides the tab bar, since its own toolbar takes the bottom of the screen.

| Tab | Shows |
|-----|-------|
| Today | The All Articles stream, which on iPad and Mac is a sidebar row. It is not limited to articles published today |
| Feeds | The subscriptions, each opening its own article list, plus Add Feed, Import OPML, and Settings |
| Starred | Starred articles from every subscribed feed |
| Search | Articles found by the words in their titles |

An account without feeds starts on Feeds, and adding the first one with Add Feed switches to Today. An OPML import stays on Feeds, where its result appears. Adding or removing a feed reloads the lists that merge feeds.

The same article can be loaded under both tabs. `ArticleListViewModel` broadcasts read and star changes, and Mark All Read, so every other loaded list copies them without another request. An article starred elsewhere is added to the Starred list the same way.

## Feed List

`ios/GoRead2/Features/FeedList/FeedListView.swift` draws the subscriptions as the iPhone's Feeds tab and as the sidebar on iPad and Mac. Each row shows an icon, the title, when the feed last had new articles, and its unread count. The time comes from `last_had_new_content`, so it says when articles arrived rather than when the server last checked, and it is left out when the server has none recorded.

The icon is the feed's initial on a color picked from its ID (`ios/GoRead2/Components/FeedIcon.swift`). The apps do not request favicons, which would tell each site who subscribes to it.

The app icon carries the account's total unread count, the same number as the All Articles row (`ios/GoRead2/Components/UnreadBadge.swift`). It changes whenever the feed list's counts do, disappears at zero, and is cleared on signing out or deleting the account. Offline, it keeps the last known count. iOS and iPadOS ask for permission to show badges the first time there is something unread. After a refusal the app does not ask again, and the choice can be changed in the system's notification settings. macOS needs no permission. Show Unread Badge in the [appearance settings](#appearance-settings) hides the badge on every platform. While it is off, the app does not ask for permission.

`ios/GoRead2/Components/BadgeRefresh.swift` updates the badge while the app is in the background, at most every 2 hours. That matches how often the server fetches feeds, and counting unread articles is the server's most expensive query. On iOS and iPadOS the system decides when to wake the app, based on how it is used, battery, and network, so checks can be hours apart. They stop while badges or Background App Refresh are off in the system settings, and after the app is force-quit, until it is next opened. On macOS the app checks while it is running, unless the count changed within the last 2 hours. Turning off Show Unread Badge stops the checks on every platform.

An import from the feed list, the settings screen, or the Mac File menu posts `OPMLTransfer.didImport`, and the feed list reloads on it. The result of an import from the feed list is text in the list, since an alert is lost when the import finishes while the file picker is still closing. It is pinned above the feeds until it is dismissed, or shown below the Import OPML button on the welcome screen when no feeds were added.

## Article List

`ios/GoRead2/Features/ArticleList/ArticleListView.swift` draws the list on every platform. Each row shows the feed name and publication date, the title, and up to two lines of the description, which `plainTextPreview` (`ios/GoRead2/Components/PlainTextPreview.swift`) reduces from HTML to plain text. Unread rows carry a dot and a semibold title.

An All/Unread control sits above the rows. It stays in place while a filter loads and when the list is empty. On Mac, the View menu's Unread Only command changes the same setting.

The list loads further pages as it scrolls. The server skips read articles a stretch at a time, so a page of an unread-only list can be empty and still have pages after it. Rather than request those one after another through months of read articles, the list stops at the first empty page and shows a Look for Older Articles button. Each tap requests up to five more pages, stopping at the first one with articles.

### New Articles

Returning to the app does not reload the article list. The age shown in each row is brought up to date. If at least 15 minutes have passed since the list was loaded or last checked, `ArticleListViewModel.checkForNewArticles()` fetches the first page in the background. When that page has unread articles missing from the list, a button with their number, such as 3 New Articles, appears over the top of the list, and rows are added only when it is tapped. On iPad and Mac, tapping it also opens the first of them; the article that was open stays in the list. Articles read or starred on another device are updated in place. An empty list shows them at once. A check that fails shows nothing. Pull-to-refresh reloads the list at any time.

The check runs sooner when the unread counts, which are fetched on every return, show something the list lacks: the count has gone up, or the list has nothing unread left. On iPhone this applies to Today. While the list has unread articles, ones dated before its oldest row don't count as new, since they are further down the same list. Once everything in it is read, they do.

On iPad, returning after at least 15 minutes goes to the new articles without a tap, and opens the first one. The button is shown instead when that would interrupt something:

- The open article is scrolled partway. The first 40 points and the last half screen don't count. After 8 hours away, this no longer applies.
- A web page, sheet, or dialog is open.
- The list or reader has been scrolled, or another article opened, since the return. Scrolling the list is detected on iPadOS 18 and later.
- The server took more than 10 seconds to answer.

A launch that reopens the last place follows the same rules, counting from when the app was left.

These checks cover All Articles and single feeds, not Starred or Search.

The accent color is the `AccentColor` asset, with separate values for the Increase Contrast setting. It colors the unread dot and controls. On iPad, the selected article has a neutral gray, inset highlight instead, so that it does not compete with the reader. On Mac, an accent color chosen in System Settings takes precedence over the asset.

## Starred and Search

Starred and Search are tabs on iPhone and sidebar rows on iPad and Mac. Both use the article list without the All/Unread control, and Mark as Read on Scroll and the automatic selection of an unread article do not apply to them.

An article that loses its star stays in the Starred list until the list next appears or reloads, so an accidental unstar can be undone.

Search runs on a pause in typing or on Return. It matches titles only, and its results are not cached. The server can return an empty page that has more pages after it, so the list keeps loading until it has results or reaches the last page. On iPad and Mac, ⌘F opens Search; on iOS 17 and macOS 14 or later, it also puts the cursor in the search field. On a Mac, opening a result takes the cursor out of the field, so the single-key shortcuts act on the article.

## Article Reader Actions

The reader carries its main actions in one toolbar group, placed in the bottom bar on iOS and iPadOS and in the window toolbar on macOS, which has no bottom bar. Text Size and Mark Unread are in the navigation bar on iOS and iPadOS, and join the rest on macOS. `ios/GoRead2/Features/ArticleReader/ArticleReaderView.swift` builds the group; the navigation controls are always present and the rest appear once an article is loaded.

| Action | SF Symbol | Behaviour |
|--------|-----------|-----------|
| Previous Article | `chevron.up` | Moves back one article, and from the end-of-list page to the last article |
| Next Article | `chevron.down` | Moves forward one article, or to the end-of-list page past the last one |
| Text Size | `textformat.size` | Opens a menu that makes the text bigger, smaller, or its actual size |
| Mark Unread | `envelope.badge`, or `envelope.open` for Mark Read | Toggles the read state. Disabled offline |
| Star | `star`, filled when starred | Toggles the starred flag through the shared list view model |
| Open in Browser | `safari` | Opens the article's source URL outside the reader's `WKWebView`. Hidden when the article carries no http or https URL |
| Share | `square.and.arrow.up` | Raises the system share sheet for the source URL |

The text size is a multiple of the system's Dynamic Type size, from 80% to 200%, and is kept on the device (`ios/GoRead2/Features/ArticleReader/ReaderTextSize.swift`). The app applies it by setting a CSS variable on the open page, which keeps the scroll position.

Moving forward from the last article always leads somewhere, whatever the read state of the list, so Next Article is enabled on the last article. `ArticleListViewModel.destination(from:offset:)` decides where, for the toolbar buttons, the swipe gestures, the j and k keys, and the Mac menu commands alike. Moving forward from the last loaded article lands on the end-of-list page at once, without waiting for another page:

- The page reads "All Caught Up!" when no loaded article is unread. Otherwise it reads "That's the Last Article" and gives the number of loaded articles still unread, which updates if a pending mark-read request completes.
- When the server reports another page, the page shows a "Checking for older articles" line while further pages load in the background. The search ends when a page brings an article, the server has no more, a fetch fails, or an unread-only list returns an empty page. In the last case the page offers the same Look for Older Articles button as the list. When an article arrives, the reader moves into it.

From the end-of-list page, moving back returns to the article it follows and continues through earlier articles, including read ones. A refresh of the list stops the background search.

Open in Browser and links tapped inside the article content take the same path, `webPage(item:)` in `SafariView.swift`: an `SFSafariViewController` sheet on iOS and iPadOS, the default browser on macOS. Links with other schemes, such as `mailto`, go to the system handler instead.

The reader's `WKWebView` treats feed content as untrusted, although the server sanitizes it. The page's own JavaScript is disabled, and the only main-frame navigations it permits are the page the reader itself loads and tapped links, which leave the reader as described above. Anything else the content attempts, such as a meta refresh or a form submission, is cancelled.

On macOS the same action is also a View menu command, ⌘⏎, published through `ReaderActions` like the other article commands and greyed out under the same rule as the toolbar button.

## Appearance Settings

`ios/GoRead2/Features/Settings/AppearanceSettingsView.swift` is a screen in the iOS settings sheet and a tab of the Mac Settings window. Its settings are kept on the device and do not sync.

| Setting | Default | Effect |
|---------|---------|--------|
| Theme | Auto | Follows the system, or stays light or dark |
| Accent Color | Blue | Tints controls, unread dots, and links in articles. On Mac, Blue follows the accent color in System Settings |
| List Density | Comfortable | Compact leaves out article previews and feed update times |
| Article Text Size | 100% | The same setting as the reader's Text Size menu |
| Show Article Images | On | Off stops the reader from requesting images, including tracking pixels |
| Mark as Read on Scroll | Off | Marks articles read as they leave the top of the list, except those the user has marked unread |
| Show Unread Badge | On | Shows the unread count on the app icon |

## Account Data and Deletion

App Store Review Guideline 5.1.1(v) requires an app that creates accounts to let them be deleted from within the app. Settings provides it on every platform: Export All Data sits in the Your Data section, and Delete Account sits in a section of its own at the bottom of the screen, below Sign Out, so it is not next to an everyday action. Both actions call the same endpoints as the web account page, described in the [API reference](api.md#get-apiaccountexport).

**Export All Data** downloads `GET /api/account/export` and offers it as `goread2-data-<date>.json`. The server streams the articles after sending the response headers, so a failure partway through leaves a truncated body; the app parses the download before offering it and reports an incomplete export as an error instead of saving it. The endpoint is rate-limited to a burst of 3 requests, refilling at 1 per minute, and a rejected request shows the server's rate-limit message.

**Delete Account** opens a confirmation sheet that states the consequences in the same terms as the web page: the account, feeds, reading history, and settings are deleted, and a GoRead2 Pro subscription ends immediately without a refund. The delete button stays disabled until the account's email address is typed, compared case-insensitively and ignoring surrounding whitespace, which is the check the server repeats on `DELETE /api/account`. The request carries the CSRF token from the last `GET /auth/me`, like every other mutation.

The server revokes every session before responding, so on success the app clears the Keychain credential and returns to the login screen, which confirms that the account has been deleted. A failure is shown inside the sheet. A 401 means the session has already ended, and returns to the login screen like any other request.

## Menu Bar and Keyboard Shortcuts

The Mac window publishes its actions as a focused scene value, `ReaderActions`, and `ios/GoRead2/App/ReaderCommands.swift` builds the File and View menus from it. An item is disabled whenever the action behind it is absent, so every command greys out at the login screen or while the Settings window holds focus, and the article commands stay disabled until a feed is selected. Mark All Read follows the article list's own rule and is offered from All Articles only, since the endpoint is account-wide.

The File menu replaces the standard New Window group, which frees ⌘N for adding a feed.

| Menu | Command | Shortcut |
|------|---------|----------|
| File | Add Feed | ⌘N |
| File | Import OPML | ⌘O |
| File | Export OPML | ⇧⌘E |
| File | Refresh Feeds | ⌘R |
| View | Next Article | ⌘↓ |
| View | Previous Article | ⌘↑ |
| View | Open in Browser | ⌘⏎ |
| View | Search Articles | ⌘F |
| View | Make Text Bigger | ⌘+ |
| View | Make Text Smaller | ⌘- |
| View | Actual Size | ⌘0 |
| View | Unread Only | ⇧⌘U |
| View | Mark All Read | ⇧⌘K |

Unread Only is a toggle and carries a checkmark while the filter is on. It is disabled in Starred and Search.

The single-key shortcuts the split view registers apply on iPad and Mac alike: `j` and `k` move between articles, `m` toggles read, `s` toggles the star, and `r` refreshes every pane. The search and text size shortcuts in the table also work on iPad.

## Running on a Physical Device

Installing on a device requires a signing identity, but not a paid Apple Developer Program membership: a free Apple ID provides a "Personal Team" that can sign builds for personal devices.

### One-time Xcode setup

1. In Xcode → Settings → Accounts, add an Apple ID. A free account gets a Personal Team automatically.
2. Open the project, select the GoRead2 target → Signing & Capabilities, and pick the team from the Team dropdown. The project already uses automatic signing, so Xcode creates the development certificate and provisioning profile itself.

### One-time device setup

1. **Connect and pair**: attach the device over USB and choose it as the run destination. Xcode prompts to pair; confirm on the device. After the first pairing, Xcode can target the device over Wi-Fi (Window → Devices and Simulators → "Connect via network").
2. **Enable Developer Mode** (iOS 16 and later): on the device, Settings → Privacy & Security → Developer Mode, toggle it on, and restart the device. The toggle only appears after the device has seen Xcode at least once.
3. **Run** from Xcode. The first install fails to launch until the signing certificate is trusted on the device: Settings → General → VPN & Device Management, select the developer app entry, and tap Trust.

Subsequent runs need none of this; select the device and run.

## Free-Account Limitations

Personal Team signing carries restrictions that paid memberships do not:

- **Installs expire after 7 days.** The app icon remains but the app refuses to launch; re-running from Xcode re-signs it and restarts the clock.
- At most 3 sideloaded apps on a device at once, and at most 10 unique bundle IDs registered per week.
- No TestFlight and no App Store distribution.
- No entitlement-gated capabilities such as push notifications. GoRead2 currently uses none, so this does not affect the app.

## Ruby Toolchain for fastlane

fastlane drives the signing and release commands in `ios/`, and the repository fixes the toolchain it runs on: a Ruby version file, and a Gemfile lock that also names the bundler that reads it.

`ios/.ruby-version` selects Ruby 3.4.8, which rbenv, chruby, and rvm read on entering the directory. Install it once with `rbenv install 3.4.8`. The version matters for architecture rather than language features: an x86_64 Ruby on an Apple silicon Mac fails `bundle install` outright, because the native extensions in fastlane's dependency graph cannot link against a `libruby` of the wrong architecture.

`ios/Gemfile.lock` pins fastlane and its transitive dependencies, and its `BUNDLED WITH` stanza names bundler 2.5.9. A newer bundler reads that stanza, installs 2.5.9, and restarts under it, so the locked versions hold with no manual step. The release runners take the same path, which is why CI and a developer machine resolve the same fastlane. Forcing a newer bundler explicitly, as in `bundle _4.0.20_ install`, still honours every locked gem version but rewrites `BUNDLED WITH`; that rewrite drops the pin for the next reader and should not be committed.

## Release Distribution

iOS and iPadOS are distributed through TestFlight, and macOS as a signed and notarized DMG on the repository's releases page. The process, its one-time setup, and the status of each platform are documented in the [Apple release guide](apple-releases.md).

## Related Documentation

- [Apple Release Guide](apple-releases.md) - TestFlight and notarized DMG releases
- [Authentication](authentication.md#native-client-flow-ios-and-macos) - The native sign-in handoff
- [API Reference](api.md) - The endpoints the app calls
- [Testing Guide](testing.md#local-dev-login-make-dev-login) - Signing the app in to a local server without Google
