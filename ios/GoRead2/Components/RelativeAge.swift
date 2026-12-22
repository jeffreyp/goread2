import Foundation

extension Date {
    /// How long ago this was, such as "5 minutes ago". Under a minute reads
    /// "just now" rather than "in 0 seconds".
    func relativeAge(now: Date = .now) -> String {
        self > now.addingTimeInterval(-60)
            ? "just now"
            : formatted(.relative(presentation: .named, unitsStyle: .wide))
    }
}
