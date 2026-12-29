import SwiftUI

/// The SwiftUI bridge for a platform's native view class, so a wrapper type
/// declares one conformance and supplies `makeUIView`/`makeNSView` under an
/// `#if` inside its body.
#if os(iOS)
typealias PlatformViewRepresentable = UIViewRepresentable
#else
typealias PlatformViewRepresentable = NSViewRepresentable
#endif

/// Shims for SwiftUI modifiers that exist only on one platform, so shared
/// views read the same on iOS and macOS instead of carrying an `#if` at
/// every call site.
extension View {
    /// Compact navigation title, matching the iOS look inside sheets and
    /// split-view columns. macOS has no title display mode, so the modifier
    /// is dropped there.
    @ViewBuilder
    func inlineNavigationTitle() -> some View {
        #if os(iOS)
        navigationBarTitleDisplayMode(.inline)
        #else
        self
        #endif
    }

    /// Half-height sheet on iOS. macOS sizes sheets from their content, so
    /// the modifier is dropped and a minimum width keeps the form readable.
    @ViewBuilder
    func mediumSheet() -> some View {
        #if os(iOS)
        presentationDetents([.medium])
        #else
        frame(minWidth: 420)
        #endif
    }
}

extension View {
    /// Number-only keyboard for numeric fields. macOS types numbers on the
    /// hardware keyboard and has no equivalent modifier.
    @ViewBuilder
    func numericKeyboard() -> some View {
        #if os(iOS)
        keyboardType(.numberPad)
        #else
        self
        #endif
    }

    /// Feed-address entry: the URL keyboard with autocapitalisation off on
    /// iOS, and autocorrection off on both platforms.
    @ViewBuilder
    func urlFieldInput() -> some View {
        #if os(iOS)
        keyboardType(.URL)
            .textInputAutocapitalization(.never)
            .autocorrectionDisabled()
        #else
        autocorrectionDisabled()
        #endif
    }

    /// Email-address entry: the email keyboard with autocapitalisation off
    /// on iOS, and autocorrection off on both platforms.
    @ViewBuilder
    func emailFieldInput() -> some View {
        #if os(iOS)
        keyboardType(.emailAddress)
            .textInputAutocapitalization(.never)
            .autocorrectionDisabled()
        #else
        autocorrectionDisabled()
        #endif
    }

    /// Fixed size for a form sheet on macOS, where a sheet otherwise sizes
    /// to its content and a grouped form collapses. iOS sheets fill the
    /// space the system gives them.
    @ViewBuilder
    func macSheetSize(width: CGFloat, height: CGFloat) -> some View {
        #if os(macOS)
        frame(width: width, height: height)
        #else
        self
        #endif
    }

    /// Bounds for a `NavigationSplitView` column. iOS and iPadOS size their
    /// columns from the device, so the constraint applies on macOS only,
    /// where a window can be any width and the three panes need floors to
    /// stay usable.
    @ViewBuilder
    func splitColumnWidth(min: CGFloat, ideal: CGFloat, max: CGFloat = .infinity) -> some View {
        #if os(macOS)
        navigationSplitViewColumnWidth(min: min, ideal: ideal, max: max)
        #else
        self
        #endif
    }

    /// Presents the account screen. iOS shows it in a sheet raised from the
    /// feed list; macOS reaches the same screen through the Settings scene in
    /// the app menu, so no sheet is attached there.
    @ViewBuilder
    func settingsSheet(isPresented: Binding<Bool>) -> some View {
        #if os(iOS)
        sheet(isPresented: isPresented) {
            SettingsView()
        }
        #else
        self
        #endif
    }

    /// Caps a full-width control on macOS, where a window is far wider than
    /// a phone and an edge-to-edge button looks wrong. iOS keeps the
    /// full-width layout.
    @ViewBuilder
    func macContentWidth(_ width: CGFloat) -> some View {
        #if os(macOS)
        frame(maxWidth: width)
        #else
        self
        #endif
    }

    /// Capsule border for small icon buttons. macOS gained the shape in
    /// 14.0, so on Ventura the button keeps its default border.
    @ViewBuilder
    func capsuleButtonShape() -> some View {
        #if os(macOS)
        if #available(macOS 14.0, *) {
            buttonBorderShape(.capsule)
        } else {
            self
        }
        #else
        buttonBorderShape(.capsule)
        #endif
    }

    /// Keeps a menu open after a choice, for controls people press several
    /// times in a row. iOS gained this in 16.4; elsewhere the menu closes.
    @ViewBuilder
    func staysOpenOnSelection() -> some View {
        #if os(iOS)
        if #available(iOS 16.4, *) {
            menuActionDismissBehavior(.disabled)
        } else {
            self
        }
        #else
        self
        #endif
    }

    /// Hides the iPhone tab bar on a pushed screen. macOS has no tab bar to
    /// hide.
    @ViewBuilder
    func hidesTabBar() -> some View {
        #if os(iOS)
        toolbar(.hidden, for: .tabBar)
        #else
        self
        #endif
    }

    /// Quiet background for the selected row of a split-view list: a gray
    /// rounded rectangle inset from the column's edges, so the selection does
    /// not compete with the reader beside it. Mac lists draw their own inset
    /// highlight, and dim it when the window loses focus, so the override
    /// applies only on iOS, where the system highlight spans the column.
    @ViewBuilder
    func selectedRowBackground(isSelected: Bool) -> some View {
        #if os(iOS)
        listRowBackground(
            RoundedRectangle(cornerRadius: 12, style: .continuous)
                .fill(isSelected ? Color(.tertiarySystemFill) : .clear)
                .padding(.horizontal, 8)
                .padding(.vertical, 4)
        )
        #else
        self
        #endif
    }

    /// Hides the accent-colored frame iPadOS draws around a list row that has
    /// keyboard focus, which a tap gives it while a hardware keyboard is
    /// attached. For rows whose selected background already marks them.
    @ViewBuilder
    func hidesRowFocusRing() -> some View {
        #if os(iOS)
        background(RowFocusRingRemover().accessibilityHidden(true))
        #else
        self
        #endif
    }

    /// Opaque sidebar background. The system sidebar list style is
    /// translucent, so on iPad the content column's selected-article
    /// highlight bleeds through in landscape. Mac sidebars are expected to
    /// keep the system material, so the override applies only on iOS.
    @ViewBuilder
    func opaqueSidebarBackground() -> some View {
        #if os(iOS)
        scrollContentBackground(.hidden)
            .background(Color(.systemBackground))
        #else
        self
        #endif
    }
}

#if os(iOS)
/// Clears the focus effect of the list cell it sits in. SwiftUI's
/// `focusEffectDisabled()` does not reach a list's cells.
private struct RowFocusRingRemover: UIViewRepresentable {
    func makeUIView(context: Context) -> UIView {
        let view = FinderView()
        view.isUserInteractionEnabled = false
        return view
    }

    func updateUIView(_ view: UIView, context: Context) {}

    private final class FinderView: UIView {
        override func didMoveToWindow() {
            super.didMoveToWindow()
            var ancestor = superview
            while let view = ancestor, !(view is UICollectionViewCell) { ancestor = view.superview }
            ancestor?.focusEffect = nil
        }
    }
}
#endif

#if os(iOS)
extension UIApplication {
    /// True while a sheet, web page, or dialog covers part of the app.
    var isPresentingScreen: Bool {
        connectedScenes.compactMap { $0 as? UIWindowScene }
            .flatMap(\.windows)
            .contains { $0.rootViewController?.presentedViewController != nil }
    }
}
#endif

extension View {
    /// Calls `action` when the user starts to scroll this view, as opposed to
    /// the app scrolling it. Never called before iOS 18.
    @ViewBuilder
    func onUserScroll(_ action: @escaping () -> Void) -> some View {
        #if os(iOS)
        if #available(iOS 18, *) {
            onScrollPhaseChange { _, phase in
                if phase == .interacting { action() }
            }
        } else {
            self
        }
        #else
        self
        #endif
    }
}

/// Toolbar placement for the reader's article navigation controls: the
/// bottom bar on iOS, the window toolbar on macOS, which has no bottom bar.
var readerToolbarPlacement: ToolbarItemPlacement {
    #if os(iOS)
    .bottomBar
    #else
    .automatic
    #endif
}

#if os(macOS)
/// Holds the window a view is in, for AppKit actions SwiftUI does not offer
/// on macOS 13, such as closing the Settings window (`dismissWindow` needs
/// macOS 14).
final class WindowReference {
    weak var window: NSWindow?
}

/// Records its window into `reference` once placed in one. Put it in a
/// background, where it has no size.
struct WindowReader: NSViewRepresentable {
    let reference: WindowReference

    func makeNSView(context: Context) -> NSView {
        ReaderView(reference: reference)
    }

    func updateNSView(_ nsView: NSView, context: Context) {}

    private final class ReaderView: NSView {
        let reference: WindowReference

        init(reference: WindowReference) {
            self.reference = reference
            super.init(frame: .zero)
        }

        required init?(coder: NSCoder) {
            fatalError("init(coder:) is not used")
        }

        override func viewDidMoveToWindow() {
            super.viewDidMoveToWindow()
            reference.window = window
        }
    }
}
#endif
