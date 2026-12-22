import Foundation

extension String {
    /// The opening text of an HTML fragment, for list rows: tags dropped,
    /// common character references decoded, whitespace collapsed. It stops
    /// once `limit` characters are collected, so a row stays cheap to build
    /// however long the article is.
    func plainTextPreview(limit: Int = 200) -> String {
        var result = ""
        var count = 0
        var needsSpace = false
        var index = startIndex

        func append(_ character: Character) {
            if character.isWhitespace {
                needsSpace = true
                return
            }
            if needsSpace, count > 0 {
                result.append(" ")
                count += 1
            }
            needsSpace = false
            result.append(character)
            count += 1
        }

        while index < endIndex, count < limit {
            let character = self[index]
            let next = self.index(after: index)
            if character == "<", next < endIndex, Self.opensTag(self[next]) {
                guard let close = self[next...].firstIndex(of: ">") else { break }
                // Inline tags sit inside words and sentences; any other tag
                // separates the text on either side of it.
                let name = self[next..<close]
                    .drop { $0 == "/" }
                    .prefix { $0.isLetter || $0.isNumber }
                    .lowercased()
                if !Self.inlineTags.contains(name) { needsSpace = true }
                index = self.index(after: close)
            } else if character == "&",
                      let semicolon = self[next...].prefix(10).firstIndex(of: ";"),
                      let decoded = Self.decodeReference(self[next..<semicolon]) {
                append(decoded)
                index = self.index(after: semicolon)
            } else {
                append(character)
                index = next
            }
        }
        return result
    }

    private static let inlineTags: Set<String> = [
        "a", "abbr", "b", "cite", "code", "del", "em", "i", "ins", "mark",
        "q", "s", "small", "span", "strong", "sub", "sup", "u",
    ]

    private static let namedReferences: [String: Character] = [
        "amp": "&", "lt": "<", "gt": ">", "quot": "\"", "apos": "'",
        "nbsp": " ", "hellip": "…", "mdash": "—", "ndash": "–",
        "lsquo": "‘", "rsquo": "’", "ldquo": "“", "rdquo": "”",
    ]

    /// Whether a character after "<" starts a tag, rather than the "<"
    /// being literal text such as "a < b".
    private static func opensTag(_ character: Character) -> Bool {
        character.isLetter || character == "/" || character == "!"
    }

    private static func decodeReference(_ name: Substring) -> Character? {
        guard name.first == "#" else { return namedReferences[String(name)] }
        let digits = name.dropFirst()
        let code = digits.first == "x" || digits.first == "X"
            ? UInt32(digits.dropFirst(), radix: 16)
            : UInt32(digits)
        return code.flatMap(Unicode.Scalar.init).map(Character.init)
    }
}
