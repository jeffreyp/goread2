package database

import "strings"

// titleMatcher reports whether a title contains every word of query, in any
// order and ignoring case. Both databases search with it, so results do not
// depend on the backend. A query with no words matches nothing.
func titleMatcher(query string) func(title string) bool {
	words := strings.Fields(strings.ToLower(query))
	return func(title string) bool {
		title = strings.ToLower(title)
		for _, word := range words {
			if !strings.Contains(title, word) {
				return false
			}
		}
		return len(words) > 0
	}
}
