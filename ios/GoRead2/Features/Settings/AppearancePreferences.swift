import SwiftUI

/// Keys for the appearance settings, all kept on the device.
enum PreferenceKey {
    static let theme = "theme"
    static let accent = "accentChoice"
    static let density = "listDensity"
    static let showsImages = "showsArticleImages"
    static let marksReadOnScroll = "marksReadOnScroll"
    static let showsUnreadBadge = "showsUnreadBadge"
}

enum ThemeChoice: String, CaseIterable, Identifiable {
    case system, light, dark

    var id: Self { self }

    var label: String {
        switch self {
        case .system: return "Auto"
        case .light: return "Light"
        case .dark: return "Dark"
        }
    }

    /// Set on the windows rather than through `preferredColorScheme`, which
    /// does not let an open sheet go back to following the system.
    @MainActor
    func apply() {
        #if os(iOS)
        let style: UIUserInterfaceStyle = switch self {
        case .system: .unspecified
        case .light: .light
        case .dark: .dark
        }
        for case let scene as UIWindowScene in UIApplication.shared.connectedScenes {
            for window in scene.windows { window.overrideUserInterfaceStyle = style }
        }
        #else
        NSApplication.shared.appearance = switch self {
        case .system: nil
        case .light: NSAppearance(named: .aqua)
        case .dark: NSAppearance(named: .darkAqua)
        }
        #endif
    }
}

enum AccentChoice: String, CaseIterable, Identifiable {
    case blue, teal, green, orange, purple

    var id: Self { self }

    var label: String { rawValue.capitalized }

    /// The light value is dark enough for text on white at 4.5:1, and the
    /// dark value for text on black. Blue is nil: it stands for the app's
    /// AccentColor asset and, on a Mac, the user's system-wide choice.
    private var hexes: (light: UInt32, dark: UInt32)? {
        switch self {
        case .blue: return nil
        case .teal: return (0x0B7285, 0x30B0C7)
        case .green: return (0x1E7B34, 0x34C759)
        case .orange: return (0xAD5200, 0xFF9F0A)
        case .purple: return (0x8E3CBF, 0xC583EA)
        }
    }

    var tint: Color? {
        hexes.map { Color(light: $0.light, dark: $0.dark) }
    }

    var color: Color { tint ?? .accentColor }

    /// The choice's own color. `accentColor` follows the tint in effect, so
    /// it cannot stand for blue while another choice is active.
    var swatch: Color {
        #if os(iOS)
        tint ?? Color("AccentColor")
        #else
        tint ?? Color(nsColor: .controlAccentColor)
        #endif
    }

    /// Link colors for the reader's stylesheet, or nothing to keep its own.
    var css: String {
        hexes.map { String(format: "--link-light: #%06X; --link-dark: #%06X;", $0.light, $0.dark) } ?? ""
    }
}

enum ListDensity: String, CaseIterable, Identifiable {
    case comfortable, compact

    var id: Self { self }

    var label: String { rawValue.capitalized }
}

private extension Color {
    init(light: UInt32, dark: UInt32) {
        func component(_ hex: UInt32, _ shift: UInt32) -> CGFloat { CGFloat((hex >> shift) & 0xFF) / 255 }
        #if os(iOS)
        self.init(uiColor: UIColor { traits in
            let hex = traits.userInterfaceStyle == .dark ? dark : light
            return UIColor(red: component(hex, 16), green: component(hex, 8), blue: component(hex, 0), alpha: 1)
        })
        #else
        self.init(nsColor: NSColor(name: nil) { appearance in
            let hex = appearance.bestMatch(from: [.aqua, .darkAqua]) == .darkAqua ? dark : light
            return NSColor(srgbRed: component(hex, 16), green: component(hex, 8), blue: component(hex, 0), alpha: 1)
        })
        #endif
    }
}

private struct AppearanceModifier: ViewModifier {
    @AppStorage(PreferenceKey.theme) private var theme = ThemeChoice.system
    @AppStorage(PreferenceKey.accent) private var accent = AccentChoice.blue

    func body(content: Content) -> some View {
        content
            .tint(accent.tint)
            .onAppear { theme.apply() }
            .onChange(of: theme) { $0.apply() }
    }
}

extension View {
    /// Applies the chosen theme and accent color. For the root view of each
    /// scene.
    func appearancePreferences() -> some View {
        modifier(AppearanceModifier())
    }
}
