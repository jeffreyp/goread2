import SwiftUI

/// The reader's text size as a multiple of the system's body size, so it
/// adds to Dynamic Type rather than replacing it. Kept on the device, and
/// shared by the reader's toolbar, the Mac View menu, and the iPad keyboard
/// shortcuts.
struct ReaderTextSize: RawRepresentable, Equatable {
    static let storageKey = "readerTextSize"
    static let standard = ReaderTextSize(percent: 100)

    private static let steps = [80, 90, 100, 115, 130, 150, 175, 200]

    /// A percentage of the system's body size.
    let rawValue: Int

    private init(percent: Int) {
        rawValue = percent
    }

    /// Snaps to the nearest step, so a value stored by a build with other
    /// steps still works.
    init?(rawValue: Int) {
        guard let nearest = Self.steps.min(by: { abs($0 - rawValue) < abs($1 - rawValue) }) else { return nil }
        self.rawValue = nearest
    }

    var scale: Double { Double(rawValue) / 100 }

    /// The next step up, or nil at the largest.
    var larger: ReaderTextSize? {
        Self.steps.first { $0 > rawValue }.map(ReaderTextSize.init(percent:))
    }

    /// The next step down, or nil at the smallest.
    var smaller: ReaderTextSize? {
        Self.steps.last { $0 < rawValue }.map(ReaderTextSize.init(percent:))
    }

    var percentage: String {
        scale.formatted(.percent.precision(.fractionLength(0)))
    }
}

/// The three text-size actions, for a menu or for hidden shortcut buttons.
struct ReaderTextSizeButtons: View {
    @AppStorage(ReaderTextSize.storageKey) private var textSize = ReaderTextSize.standard

    var body: some View {
        Button {
            if let larger = textSize.larger { textSize = larger }
        } label: {
            Label("Make Text Bigger", systemImage: "textformat.size.larger")
        }
        .keyboardShortcut("+")
        .disabled(textSize.larger == nil)

        Button {
            if let smaller = textSize.smaller { textSize = smaller }
        } label: {
            Label("Make Text Smaller", systemImage: "textformat.size.smaller")
        }
        .keyboardShortcut("-")
        .disabled(textSize.smaller == nil)

        Button {
            textSize = .standard
        } label: {
            Label("Actual Size", systemImage: "textformat.size")
        }
        .keyboardShortcut("0")
        .disabled(textSize == .standard)
    }
}
