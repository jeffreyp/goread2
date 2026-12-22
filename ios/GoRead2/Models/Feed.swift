import Foundation

/// Mirrors the JSON emitted for database.Feed by the Go handlers.
struct Feed: Codable, Identifiable, Hashable {
    let id: Int
    let title: String
    let url: String
    let description: String
    let createdAt: Date
    let updatedAt: Date
    let lastFetch: Date
    /// When the server last found new articles. Nil in a feed list cached
    /// by a build that did not keep it.
    let lastHadNewContent: Date?

    /// `lastHadNewContent`, or nil when the server has never recorded one:
    /// Go encodes an unset time as the year 1.
    var lastUpdated: Date? {
        lastHadNewContent.flatMap { $0.timeIntervalSince1970 > 0 ? $0 : nil }
    }
}

extension Feed {
    init(from decoder: Decoder) throws {
        let container = try decoder.container(keyedBy: CodingKeys.self)
        id = try container.decode(Int.self, forKey: .id)
        title = try container.decode(String.self, forKey: .title)
        url = try container.decode(String.self, forKey: .url)
        description = try container.decode(String.self, forKey: .description)
        createdAt = try container.decode(Date.self, forKey: .createdAt)
        updatedAt = try container.decode(Date.self, forKey: .updatedAt)
        lastFetch = try container.decode(Date.self, forKey: .lastFetch)
        // Only shown as a caption, so an unreadable value is dropped rather
        // than failing the whole feed list.
        lastHadNewContent = try? container.decode(Date.self, forKey: .lastHadNewContent)
    }

    private enum CodingKeys: String, CodingKey {
        case id, title, url, description, createdAt, updatedAt, lastFetch, lastHadNewContent
    }
}
