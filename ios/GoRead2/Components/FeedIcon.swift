import SwiftUI

/// A rounded tile with a feed's initial, to tell feeds apart at a glance.
/// The color comes from the feed's ID, so it is the same on every launch
/// and device, and nothing is requested from the feed's site.
struct FeedIcon: View {
    let feed: Feed

    @ScaledMetric(relativeTo: .subheadline) private var size: CGFloat = 28

    /// Each is dark enough for white text at 4.5:1.
    private static let colors: [Color] = [
        Color(red: 0.05, green: 0.40, blue: 0.80),
        Color(red: 0.72, green: 0.20, blue: 0.13),
        Color(red: 0.06, green: 0.46, blue: 0.43),
        Color(red: 0.60, green: 0.33, blue: 0.02),
        Color(red: 0.49, green: 0.23, blue: 0.80),
        Color(red: 0.08, green: 0.47, blue: 0.22),
        Color(red: 0.70, green: 0.13, blue: 0.40),
        Color(red: 0.31, green: 0.27, blue: 0.80),
    ]

    var body: some View {
        RoundedRectangle(cornerRadius: size / 4, style: .continuous)
            .fill(Self.colors[abs(feed.id % Self.colors.count)])
            .frame(width: size, height: size)
            .overlay {
                Text(initial)
                    .font(.system(size: size / 2, weight: .semibold, design: .rounded))
                    .foregroundColor(.white)
            }
            // The feed's title is always beside it.
            .accessibilityHidden(true)
    }

    private var initial: String {
        feed.title.first { $0.isLetter || $0.isNumber }.map { String($0).uppercased() } ?? "#"
    }
}
