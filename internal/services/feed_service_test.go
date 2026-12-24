package services

import (
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"sync"
	"testing"
	"time"

	"github.com/jeffreyp/goread2/internal/database"
)

// Test RSS feed without title tags (like Mastodon)
const MastodonStyleRSSXML = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0" xmlns:webfeeds="http://webfeeds.org/rss/1.0" xmlns:media="http://search.yahoo.com/mrss/">
  <channel>
    <title>Test Mastodon User</title>
    <description>Public posts from @testuser@mastodon.social</description>
    <link>https://mastodon.social/@testuser</link>
    <item>
      <guid isPermaLink="true">https://mastodon.social/@testuser/115329840719892796</guid>
      <link>https://mastodon.social/@testuser/115329840719892796</link>
      <pubDate>Mon, 06 Oct 2025 23:35:12 +0000</pubDate>
      <description>&lt;p&gt;This is my first test post about renewable energy. It's a very interesting topic!&lt;/p&gt;</description>
    </item>
    <item>
      <guid isPermaLink="true">https://mastodon.social/@testuser/115327696947026496</guid>
      <link>https://mastodon.social/@testuser/115327696947026496</link>
      <pubDate>Mon, 06 Oct 2025 14:30:00 +0000</pubDate>
      <description>&lt;p&gt;Another post here with some content. This one is about technology and innovation in the modern world.&lt;/p&gt;</description>
    </item>
  </channel>
</rss>`

// Test RSS feed with empty title tags
const EmptyTitleRSSXML = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>Test RSS Feed</title>
    <description>A test feed with empty titles</description>
    <link>https://test.com</link>
    <item>
      <title></title>
      <link>https://test.com/article1</link>
      <description>This is a test article with an empty title tag.</description>
      <pubDate>Mon, 01 Jan 2023 12:00:00 GMT</pubDate>
    </item>
  </channel>
</rss>`

func TestParseMastodonRSSFeed(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()

	fs := NewFeedService(db, nil)

	// Parse the Mastodon-style RSS (no title tags)
	feedData, err := fs.parseFeedFromBytes([]byte(MastodonStyleRSSXML), "https://mastodon.social/@testuser")
	if err != nil {
		t.Fatalf("Failed to parse Mastodon RSS feed: %v", err)
	}

	// Verify feed title
	if feedData.Title != "Test Mastodon User" {
		t.Errorf("Expected feed title 'Test Mastodon User', got '%s'", feedData.Title)
	}

	// Verify we have 2 articles
	if len(feedData.Articles) != 2 {
		t.Fatalf("Expected 2 articles, got %d", len(feedData.Articles))
	}

	// Verify first article title is NOT the numeric ID
	firstArticle := feedData.Articles[0]
	if firstArticle.Title == "115329840719892796" {
		t.Errorf("Article title should not be the numeric ID, got '%s'", firstArticle.Title)
	}

	// Verify first article title is extracted from description
	expectedPrefix := "This is my first test post about renewable energy"
	if len(firstArticle.Title) < len(expectedPrefix) {
		t.Errorf("Expected article title to start with description text, got '%s'", firstArticle.Title)
	}

	// Verify the title doesn't contain HTML tags
	if containsHTMLTags(firstArticle.Title) {
		t.Errorf("Article title should not contain HTML tags, got '%s'", firstArticle.Title)
	}

	// Verify second article
	secondArticle := feedData.Articles[1]
	if secondArticle.Title == "115327696947026496" {
		t.Errorf("Second article title should not be the numeric ID, got '%s'", secondArticle.Title)
	}
}

func TestParseEmptyTitleRSSFeed(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()

	fs := NewFeedService(db, nil)

	// Parse RSS feed with empty title tags
	feedData, err := fs.parseFeedFromBytes([]byte(EmptyTitleRSSXML), "https://test.com/feed")
	if err != nil {
		t.Fatalf("Failed to parse RSS feed with empty titles: %v", err)
	}

	// Verify we have 1 article
	if len(feedData.Articles) != 1 {
		t.Fatalf("Expected 1 article, got %d", len(feedData.Articles))
	}

	// Verify article title is generated from description
	article := feedData.Articles[0]
	if article.Title == "" {
		t.Errorf("Article title should be generated from description, got empty string")
	}

	expectedPrefix := "This is a test article"
	if len(article.Title) < len(expectedPrefix) {
		t.Errorf("Expected article title to start with description text, got '%s'", article.Title)
	}
}

// TestParseFeedDate verifies that publish dates in common non-strict formats
// are parsed correctly instead of silently falling back to time.Now(), which
// was causing articles across a whole feed to cluster together by fetch time
// (gr-gvt6).
func TestParseFeedDate(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()

	fs := NewFeedService(db, nil)

	t.Run("RSS pubDate with named timezone (RFC1123)", func(t *testing.T) {
		const xmlBody = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>Test Feed</title>
    <item>
      <title>Article</title>
      <link>https://test.com/a</link>
      <pubDate>Mon, 01 Jan 2023 12:00:00 GMT</pubDate>
    </item>
  </channel>
</rss>`
		feedData, err := fs.parseFeedFromBytes([]byte(xmlBody), "https://test.com/feed")
		if err != nil {
			t.Fatalf("Failed to parse RSS feed: %v", err)
		}
		got := feedData.Articles[0].PublishedAt
		want := time.Date(2023, 1, 1, 12, 0, 0, 0, time.UTC)
		if !got.Equal(want) {
			t.Errorf("PublishedAt = %v, want %v (should not fall back to time.Now())", got, want)
		}
	})

	t.Run("RSS pubDate with 2-digit year", func(t *testing.T) {
		const xmlBody = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>Test Feed</title>
    <item>
      <title>Article</title>
      <link>https://test.com/a</link>
      <pubDate>Mon, 01 Jan 23 12:00:00 +0000</pubDate>
    </item>
  </channel>
</rss>`
		feedData, err := fs.parseFeedFromBytes([]byte(xmlBody), "https://test.com/feed")
		if err != nil {
			t.Fatalf("Failed to parse RSS feed: %v", err)
		}
		got := feedData.Articles[0].PublishedAt
		if got.Year() != 2023 {
			t.Errorf("PublishedAt year = %d, want 2023 (should not fall back to time.Now())", got.Year())
		}
	})

	t.Run("RDF date-only ISO8601", func(t *testing.T) {
		const xmlBody = `<?xml version="1.0" encoding="UTF-8"?>
<rdf:RDF xmlns:rdf="http://www.w3.org/1999/02/22-rdf-syntax-ns#" xmlns="http://purl.org/rss/1.0/" xmlns:dc="http://purl.org/dc/elements/1.1/">
  <channel>
    <title>Test RDF Feed</title>
  </channel>
  <item>
    <title>Article</title>
    <link>https://test.com/a</link>
    <dc:date>2023-01-01</dc:date>
  </item>
</rdf:RDF>`
		feedData, err := fs.parseFeedFromBytes([]byte(xmlBody), "https://test.com/feed")
		if err != nil {
			t.Fatalf("Failed to parse RDF feed: %v", err)
		}
		got := feedData.Articles[0].PublishedAt
		want := time.Date(2023, 1, 1, 0, 0, 0, 0, time.UTC)
		if !got.Equal(want) {
			t.Errorf("PublishedAt = %v, want %v (should not fall back to time.Now())", got, want)
		}
	})

	t.Run("unparseable date still falls back to time.Now()", func(t *testing.T) {
		const xmlBody = `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>Test Feed</title>
    <item>
      <title>Article</title>
      <link>https://test.com/a</link>
      <pubDate>not a date</pubDate>
    </item>
  </channel>
</rss>`
		before := time.Now()
		feedData, err := fs.parseFeedFromBytes([]byte(xmlBody), "https://test.com/feed")
		if err != nil {
			t.Fatalf("Failed to parse RSS feed: %v", err)
		}
		got := feedData.Articles[0].PublishedAt
		if got.Before(before) || got.After(time.Now()) {
			t.Errorf("PublishedAt = %v, want approximately now", got)
		}
	})
}

func TestStripHTMLTags(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()

	fs := NewFeedService(db, nil)

	tests := []struct {
		name     string
		input    string
		expected string
	}{
		{
			name:     "Simple HTML paragraph",
			input:    "<p>Hello world</p>",
			expected: "Hello world",
		},
		{
			name:     "Multiple tags",
			input:    "<p>This is <strong>bold</strong> text</p>",
			expected: "This is bold text",
		},
		{
			name:     "HTML entities",
			input:    "&lt;p&gt;Test &amp; verify&lt;/p&gt;",
			expected: "<p>Test & verify</p>",
		},
		{
			// &amp;quot; is double-encoded: HTML parser decodes &amp; → &, leaving &quot; as
			// literal text (correct single-pass behaviour; old char-by-char code did two passes).
			name:     "Complex Mastodon content",
			input:    "&lt;p&gt;It&#39;s cruel to show me &amp;quot;cool&amp;quot; news&lt;/p&gt;",
			expected: "<p>It's cruel to show me &quot;cool&quot; news</p>",
		},
		{
			name:     "Unclosed tag does not swallow content",
			input:    "<p>Start <b>bold content without closing tag",
			expected: "Start bold content without closing tag",
		},
		{
			name:     "Nested unclosed tags",
			input:    "<div><p>Text inside <span>nested",
			expected: "Text inside nested",
		},
		{
			name:     "Empty string",
			input:    "",
			expected: "",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := fs.stripHTMLTags(tt.input)
			if result != tt.expected {
				t.Errorf("stripHTMLTags(%q) = %q, expected %q", tt.input, result, tt.expected)
			}
		})
	}
}

func TestGenerateFallbackTitle(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()

	fs := NewFeedService(db, nil)

	tests := []struct {
		name          string
		link          string
		description   string
		shouldNotBe   string // What the title should NOT be
		shouldContain string // What the title SHOULD contain (optional)
	}{
		{
			name:          "Mastodon post with numeric ID in URL",
			link:          "https://mastodon.social/@user/115329840719892796",
			description:   "<p>This is a test post about something interesting</p>",
			shouldNotBe:   "115329840719892796",
			shouldContain: "This is a test post",
		},
		{
			name:          "Empty description, numeric URL",
			link:          "https://example.com/posts/123456789",
			description:   "",
			shouldNotBe:   "123456789",
			shouldContain: "Untitled",
		},
		{
			name:          "Valid URL slug",
			link:          "https://example.com/my-awesome-article",
			description:   "",
			shouldContain: "My Awesome Article",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := fs.generateFallbackTitle(tt.link, tt.description)

			if tt.shouldNotBe != "" && result == tt.shouldNotBe {
				t.Errorf("generateFallbackTitle should not return %q, got %q", tt.shouldNotBe, result)
			}

			if tt.shouldContain != "" && len(result) > 0 {
				// For "Untitled" check
				if tt.shouldContain == "Untitled" && result != "Untitled Article" {
					t.Errorf("Expected 'Untitled Article', got %q", result)
				}
				// For content checks, just verify it's not the numeric ID
				if tt.shouldContain != "Untitled" && result == tt.shouldNotBe {
					t.Errorf("Result should contain meaningful text, got numeric ID: %q", result)
				}
			}
		})
	}
}

// Helper function
func containsHTMLTags(s string) bool {
	return len(s) > 0 && (s[0] == '<' || containsChar(s, '<'))
}

func containsChar(s string, c rune) bool {
	for _, r := range s {
		if r == c {
			return true
		}
	}
	return false
}

// Helper method to parse feed from bytes for testing
func (fs *FeedService) parseFeedFromBytes(body []byte, feedURL string) (*FeedData, error) {
	// Handle character encoding conversion
	body, err := fs.convertToUTF8(body)
	if err != nil {
		return nil, err
	}

	// Special handling for feeds with media namespace conflicts
	body = fs.preprocessXMLForMediaConflicts(body)

	// Try parsing as RSS 2.0 first
	var rss RSS
	if err := unmarshalXML(body, &rss); err == nil && rss.XMLName.Local == "rss" {
		return fs.convertRSSToFeedData(&rss, feedURL), nil
	}

	// Try parsing as RDF/RSS 1.0
	var rdf RDF
	if err := unmarshalXML(body, &rdf); err == nil && rdf.XMLName.Local == "RDF" {
		return fs.convertRDFToFeedData(&rdf, feedURL), nil
	}

	// Try parsing as Atom
	var atom Atom
	if err := unmarshalXML(body, &atom); err == nil && atom.XMLName.Local == "feed" {
		return fs.convertAtomToFeedData(&atom, feedURL), nil
	}

	return nil, fmt.Errorf("%w: unsupported feed format or invalid XML", ErrInvalidFeedFormat)
}

// Helper for XML unmarshaling
func unmarshalXML(data []byte, v interface{}) error {
	return xml.Unmarshal(data, v)
}

// TestAddFeedWithMockHTTP tests adding a feed using a mock HTTP server
func TestAddFeedWithMockHTTP(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()

	// Create feed service
	fs := NewFeedService(db, nil)

	// Create sample RSS XML
	sampleRSS := `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>Test Feed</title>
    <description>A test RSS feed</description>
    <link>https://test.com</link>
    <item>
      <title>Test Article</title>
      <link>https://test.com/article1</link>
      <description>This is a test article</description>
      <pubDate>Mon, 01 Jan 2023 12:00:00 GMT</pubDate>
    </item>
  </channel>
</rss>`

	// Create mock HTTP server
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(sampleRSS))
	}))
	defer mockServer.Close()

	// Inject mock HTTP client
	fs.SetHTTPClient(&mockHTTPClient{Server: mockServer})

	// Add feed using mock server URL
	feed, err := fs.AddFeed(mockServer.URL)
	if err != nil {
		t.Fatalf("AddFeed failed: %v", err)
	}

	// Verify feed was added correctly
	if feed.Title != "Test Feed" {
		t.Errorf("Expected feed title 'Test Feed', got '%s'", feed.Title)
	}

	if feed.Description != "A test RSS feed" {
		t.Errorf("Expected description 'A test RSS feed', got '%s'", feed.Description)
	}

	// Verify article was added
	articles, err := db.GetArticles(feed.ID)
	if err != nil {
		t.Fatalf("GetArticles failed: %v", err)
	}

	if len(articles) != 1 {
		t.Fatalf("Expected 1 article, got %d", len(articles))
	}

	// The feed service applies title fallback logic for short titles
	// So we just verify we got an article with a non-empty title
	if articles[0].Title == "" {
		t.Error("Article title should not be empty")
	}
}

// mockHTTPClient implements the HTTPClient interface for testing
type mockHTTPClient struct {
	Server *httptest.Server
}

func (m *mockHTTPClient) Do(req *http.Request) (*http.Response, error) {
	return m.Server.Client().Do(req)
}

// TestExportOPML tests the OPML export functionality
func TestExportOPML(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()

	fs := NewFeedService(db, nil)

	// Create a test user
	testUser := &database.User{
		GoogleID: "test-user-export-opml",
		Email:    "test-export@example.com",
		Name:     "Test User",
	}
	if err := db.CreateUser(testUser); err != nil {
		t.Fatalf("Failed to create test user: %v", err)
	}

	// Add test feeds
	feed1 := &database.Feed{
		Title:       "Test Feed 1",
		URL:         "https://example.com/feed1.xml",
		Description: "First test feed",
	}
	if err := db.AddFeed(feed1); err != nil {
		t.Fatalf("Failed to add feed1: %v", err)
	}

	feed2 := &database.Feed{
		Title:       "Test Feed 2",
		URL:         "https://example.com/feed2.xml",
		Description: "Second test feed",
	}
	if err := db.AddFeed(feed2); err != nil {
		t.Fatalf("Failed to add feed2: %v", err)
	}

	// Subscribe user to the feeds
	if err := db.SubscribeUserToFeed(testUser.ID, feed1.ID); err != nil {
		t.Fatalf("Failed to subscribe to feed1: %v", err)
	}
	if err := db.SubscribeUserToFeed(testUser.ID, feed2.ID); err != nil {
		t.Fatalf("Failed to subscribe to feed2: %v", err)
	}

	// Export OPML
	opmlData, err := fs.ExportOPML(testUser.ID)
	if err != nil {
		t.Fatalf("Failed to export OPML: %v", err)
	}

	// Verify the XML is valid
	var opml OPML
	if err := xml.Unmarshal(opmlData, &opml); err != nil {
		t.Fatalf("Failed to parse exported OPML: %v", err)
	}

	// Verify the OPML structure
	if opml.Head.Title != "GoRead2 Subscriptions" {
		t.Errorf("Expected OPML title 'GoRead2 Subscriptions', got '%s'", opml.Head.Title)
	}

	// Verify we have the correct number of feeds
	if len(opml.Body.Outlines) != 2 {
		t.Fatalf("Expected 2 feeds in OPML, got %d", len(opml.Body.Outlines))
	}

	// Verify feed details
	feedsFound := make(map[string]bool)
	for _, outline := range opml.Body.Outlines {
		if outline.Type != "rss" {
			t.Errorf("Expected outline type 'rss', got '%s'", outline.Type)
		}

		// Check feed1
		if outline.XMLURL == "https://example.com/feed1.xml" {
			feedsFound["feed1"] = true
			if outline.Title != "Test Feed 1" {
				t.Errorf("Expected feed1 title 'Test Feed 1', got '%s'", outline.Title)
			}
			if outline.Text != "Test Feed 1" {
				t.Errorf("Expected feed1 text 'Test Feed 1', got '%s'", outline.Text)
			}
		}

		// Check feed2
		if outline.XMLURL == "https://example.com/feed2.xml" {
			feedsFound["feed2"] = true
			if outline.Title != "Test Feed 2" {
				t.Errorf("Expected feed2 title 'Test Feed 2', got '%s'", outline.Title)
			}
			if outline.Text != "Test Feed 2" {
				t.Errorf("Expected feed2 text 'Test Feed 2', got '%s'", outline.Text)
			}
		}
	}

	// Verify both feeds were found
	if !feedsFound["feed1"] {
		t.Error("Feed1 not found in exported OPML")
	}
	if !feedsFound["feed2"] {
		t.Error("Feed2 not found in exported OPML")
	}

	// Verify XML header is present
	if len(opmlData) < 5 || string(opmlData[:5]) != "<?xml" {
		t.Error("OPML should start with XML declaration")
	}
}

// TestExportOPMLEmptyFeeds tests OPML export with no feeds
func TestExportOPMLEmptyFeeds(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()

	fs := NewFeedService(db, nil)

	// Create a test user with no feeds
	testUser := &database.User{
		GoogleID: "test-user-empty-opml",
		Email:    "test-empty@example.com",
		Name:     "Test User Empty",
	}
	if err := db.CreateUser(testUser); err != nil {
		t.Fatalf("Failed to create test user: %v", err)
	}

	// Export OPML (should work even with no feeds)
	opmlData, err := fs.ExportOPML(testUser.ID)
	if err != nil {
		t.Fatalf("Failed to export OPML for user with no feeds: %v", err)
	}

	// Verify the XML is valid
	var opml OPML
	if err := xml.Unmarshal(opmlData, &opml); err != nil {
		t.Fatalf("Failed to parse exported OPML: %v", err)
	}

	// Verify we have zero feeds
	if len(opml.Body.Outlines) != 0 {
		t.Errorf("Expected 0 feeds in OPML for user with no subscriptions, got %d", len(opml.Body.Outlines))
	}
}

// TestShouldCheckFeed tests the smart prioritization logic
func TestShouldCheckFeed(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()

	fs := NewFeedService(db, nil)
	now := time.Now()

	tests := []struct {
		name          string
		feed          database.Feed
		expectedCheck bool
		description   string
	}{
		{
			name: "never checked feed",
			feed: database.Feed{
				ID:          1,
				LastChecked: time.Time{}, // Zero time = never checked
			},
			expectedCheck: true,
			description:   "feeds never checked should always be checked",
		},
		{
			name: "active feed with known interval",
			feed: database.Feed{
				ID:                    2,
				LastChecked:           now.Add(-31 * time.Minute),
				LastHadNewContent:     now.Add(-1 * time.Hour),
				AverageUpdateInterval: 3600, // 1 hour average
			},
			expectedCheck: true,
			description:   "feed checked 31 min ago with 1hr interval (>50% threshold) should be checked",
		},
		{
			name: "active feed too soon",
			feed: database.Feed{
				ID:                    3,
				LastChecked:           now.Add(-10 * time.Minute),
				LastHadNewContent:     now.Add(-30 * time.Minute),
				AverageUpdateInterval: 3600, // 1 hour average
			},
			expectedCheck: false,
			description:   "feed checked 10 min ago with 1hr interval (<50% threshold) should be skipped",
		},
		{
			name: "recent active feed no interval data",
			feed: database.Feed{
				ID:                    4,
				LastChecked:           now.Add(-20 * time.Minute),
				LastHadNewContent:     now.Add(-5 * 24 * time.Hour), // 5 days ago
				AverageUpdateInterval: 0,                            // No historical data
			},
			expectedCheck: false,
			description:   "feed checked 20 min ago, active < 1 week, check every 30 min",
		},
		{
			name: "recent active feed ready",
			feed: database.Feed{
				ID:                    5,
				LastChecked:           now.Add(-31 * time.Minute),
				LastHadNewContent:     now.Add(-5 * 24 * time.Hour), // 5 days ago
				AverageUpdateInterval: 0,
			},
			expectedCheck: true,
			description:   "feed checked 31 min ago, active < 1 week, should be checked",
		},
		{
			name: "regular feed not ready",
			feed: database.Feed{
				ID:                    6,
				LastChecked:           now.Add(-45 * time.Minute),
				LastHadNewContent:     now.Add(-20 * 24 * time.Hour), // 20 days ago
				AverageUpdateInterval: 0,
			},
			expectedCheck: false,
			description:   "feed checked 45 min ago, active < 1 month, check every 1 hour",
		},
		{
			name: "regular feed ready",
			feed: database.Feed{
				ID:                    7,
				LastChecked:           now.Add(-61 * time.Minute),
				LastHadNewContent:     now.Add(-20 * 24 * time.Hour), // 20 days ago
				AverageUpdateInterval: 0,
			},
			expectedCheck: true,
			description:   "feed checked 61 min ago, active < 1 month, should be checked",
		},
		{
			name: "dormant feed not ready",
			feed: database.Feed{
				ID:                    8,
				LastChecked:           now.Add(-5 * time.Hour),
				LastHadNewContent:     now.Add(-40 * 24 * time.Hour), // 40 days ago
				AverageUpdateInterval: 0,
			},
			expectedCheck: false,
			description:   "feed checked 5 hours ago, dormant > 1 month, check every 6 hours",
		},
		{
			name: "dormant feed ready",
			feed: database.Feed{
				ID:                    9,
				LastChecked:           now.Add(-7 * time.Hour),
				LastHadNewContent:     now.Add(-40 * 24 * time.Hour), // 40 days ago
				AverageUpdateInterval: 0,
			},
			expectedCheck: true,
			description:   "feed checked 7 hours ago, dormant > 1 month, should be checked",
		},
		{
			name: "never had content",
			feed: database.Feed{
				ID:                    10,
				LastChecked:           now.Add(-45 * time.Minute),
				LastHadNewContent:     time.Time{}, // Never had new content
				AverageUpdateInterval: 0,
			},
			expectedCheck: false,
			description:   "feed with no content history, check every 1 hour",
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			result := fs.shouldCheckFeed(tt.feed, now)
			if result != tt.expectedCheck {
				t.Errorf("%s: expected shouldCheckFeed=%v, got %v",
					tt.description, tt.expectedCheck, result)
			}
		})
	}
}

// TestUpdateFeedTracking tests the feed tracking update logic
func TestUpdateFeedTracking(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()

	fs := NewFeedService(db, nil)

	// Create a test feed
	feed := &database.Feed{
		Title:       "Test Feed",
		URL:         "https://example.com/feed.xml",
		Description: "Test feed for tracking",
	}
	if err := db.AddFeed(feed); err != nil {
		t.Fatalf("Failed to add test feed: %v", err)
	}

	t.Run("first content update", func(t *testing.T) {
		now := time.Now()
		feed.LastChecked = now
		feed.LastHadNewContent = time.Time{} // No previous content
		feed.AverageUpdateInterval = 0

		err := fs.updateFeedTracking(*feed, true)
		if err != nil {
			t.Fatalf("updateFeedTracking failed: %v", err)
		}

		// Fetch the updated feed
		updatedFeed, err := db.GetFeedByURL(feed.URL)
		if err != nil {
			t.Fatalf("Failed to get updated feed: %v", err)
		}

		// LastHadNewContent should be updated
		if updatedFeed.LastHadNewContent.IsZero() {
			t.Error("LastHadNewContent should be set after first content update")
		}

		// AverageUpdateInterval should still be 0 (no previous interval to calculate)
		if updatedFeed.AverageUpdateInterval != 0 {
			t.Errorf("Expected AverageUpdateInterval=0 on first update, got %d", updatedFeed.AverageUpdateInterval)
		}
	})

	t.Run("subsequent content update calculates interval", func(t *testing.T) {
		// Set up feed with previous content
		previousContentTime := time.Now().Add(-2 * time.Hour)
		feed.LastHadNewContent = previousContentTime
		feed.AverageUpdateInterval = 0

		now := time.Now()
		feed.LastChecked = now

		err := fs.updateFeedTracking(*feed, true)
		if err != nil {
			t.Fatalf("updateFeedTracking failed: %v", err)
		}

		// Fetch the updated feed
		updatedFeed, err := db.GetFeedByURL(feed.URL)
		if err != nil {
			t.Fatalf("Failed to get updated feed: %v", err)
		}

		// AverageUpdateInterval should be set (approximately 2 hours = 7200 seconds)
		expectedInterval := 2 * 3600 // 2 hours in seconds
		tolerance := 60              // Allow 60 seconds tolerance
		if updatedFeed.AverageUpdateInterval < expectedInterval-tolerance ||
			updatedFeed.AverageUpdateInterval > expectedInterval+tolerance {
			t.Errorf("Expected AverageUpdateInterval around %d seconds, got %d",
				expectedInterval, updatedFeed.AverageUpdateInterval)
		}
	})

	t.Run("running average calculation", func(t *testing.T) {
		// Set up feed with existing average (1 hour)
		previousContentTime := time.Now().Add(-2 * time.Hour)
		feed.LastHadNewContent = previousContentTime
		feed.AverageUpdateInterval = 3600 // 1 hour

		now := time.Now()
		feed.LastChecked = now

		err := fs.updateFeedTracking(*feed, true)
		if err != nil {
			t.Fatalf("updateFeedTracking failed: %v", err)
		}

		// Fetch the updated feed
		updatedFeed, err := db.GetFeedByURL(feed.URL)
		if err != nil {
			t.Fatalf("Failed to get updated feed: %v", err)
		}

		// New interval is 2 hours (7200 seconds)
		// Running average = (3600*7 + 7200*3) / 10 = (25200 + 21600) / 10 = 4680
		expectedAverage := 4680
		tolerance := 60
		if updatedFeed.AverageUpdateInterval < expectedAverage-tolerance ||
			updatedFeed.AverageUpdateInterval > expectedAverage+tolerance {
			t.Errorf("Expected AverageUpdateInterval around %d seconds (70%% old + 30%% new), got %d",
				expectedAverage, updatedFeed.AverageUpdateInterval)
		}
	})

	t.Run("no new content does not update LastHadNewContent", func(t *testing.T) {
		// Set up feed with previous content time
		previousContentTime := time.Now().Add(-5 * time.Hour)
		feed.LastHadNewContent = previousContentTime
		oldInterval := feed.AverageUpdateInterval

		now := time.Now()
		feed.LastChecked = now

		err := fs.updateFeedTracking(*feed, false) // No new content
		if err != nil {
			t.Fatalf("updateFeedTracking failed: %v", err)
		}

		// Fetch the updated feed
		updatedFeed, err := db.GetFeedByURL(feed.URL)
		if err != nil {
			t.Fatalf("Failed to get updated feed: %v", err)
		}

		// LastHadNewContent should not be updated (within 1 second tolerance)
		timeDiff := updatedFeed.LastHadNewContent.Sub(previousContentTime)
		if timeDiff > time.Second || timeDiff < -time.Second {
			t.Error("LastHadNewContent should not be updated when no new content")
		}

		// AverageUpdateInterval should not change
		if updatedFeed.AverageUpdateInterval != oldInterval {
			t.Errorf("Expected AverageUpdateInterval unchanged (%d), got %d",
				oldInterval, updatedFeed.AverageUpdateInterval)
		}
	})
}

// TestAddFeedErrorInvalidURL tests that invalid URLs return ErrInvalidURL
func TestAddFeedErrorInvalidURL(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()

	fs := NewFeedService(db, nil)

	// Create test user
	user := &database.User{
		GoogleID: "test-user-error-invalid-url",
		Email:    "test@example.com",
		Name:     "Test User",
	}
	if err := db.CreateUser(user); err != nil {
		t.Fatalf("Failed to create user: %v", err)
	}

	// Test various invalid URLs
	testCases := []struct {
		url          string
		expectedErrs []error
	}{
		{"", []error{ErrInvalidURL}},                                        // Empty URL
		{"javascript:alert('xss')", []error{ErrInvalidURL, ErrSSRFBlocked}}, // Invalid scheme
		{"not-a-url", []error{ErrNetworkError}},                             // DNS lookup fails
	}

	for _, tc := range testCases {
		_, err := fs.AddFeedForUser(user.ID, tc.url)
		if err == nil {
			t.Errorf("Expected error for invalid URL '%s', got nil", tc.url)
			continue
		}

		// Check if error matches any of the expected errors
		matched := false
		for _, expectedErr := range tc.expectedErrs {
			if errors.Is(err, expectedErr) {
				matched = true
				break
			}
		}
		if !matched {
			t.Errorf("Expected one of %v for '%s', got: %v", tc.expectedErrs, tc.url, err)
		}
	}
}

// TestAddFeedErrorSSRFBlocked tests that SSRF-blocked URLs return ErrSSRFBlocked
func TestAddFeedErrorSSRFBlocked(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()

	fs := NewFeedService(db, nil)

	// Create test user
	user := &database.User{
		GoogleID: "test-user-error-ssrf",
		Email:    "test-ssrf@example.com",
		Name:     "Test User SSRF",
	}
	if err := db.CreateUser(user); err != nil {
		t.Fatalf("Failed to create user: %v", err)
	}

	// Test SSRF-blocked URLs
	testCases := []string{
		"http://localhost/feed.xml",
		"http://127.0.0.1/rss",
		"http://192.168.1.1/feed",
		"http://10.0.0.1/rss.xml",
	}

	for _, testURL := range testCases {
		_, err := fs.AddFeedForUser(user.ID, testURL)
		if err == nil {
			t.Errorf("Expected error for SSRF-blocked URL '%s', got nil", testURL)
			continue
		}

		if !errors.Is(err, ErrSSRFBlocked) {
			t.Errorf("Expected ErrSSRFBlocked for '%s', got: %v", testURL, err)
		}
	}
}

// Note: Testing invalid format and 404 responses via integration tests is complex
// due to SSRF protection. These error conditions are tested via unit tests of
// the fetchFeed function and HTTP handler tests.

// TestGetErrorDetails tests the GetErrorDetails function
func TestGetErrorDetails(t *testing.T) {
	testCases := []struct {
		err              error
		expectedCode     string
		expectedContains string
	}{
		{
			err:              ErrInvalidURL,
			expectedCode:     ErrorCodeInvalidURL,
			expectedContains: "valid website URL",
		},
		{
			err:              ErrFeedNotFound,
			expectedCode:     ErrorCodeFeedNotFound,
			expectedContains: "No RSS/Atom feeds found",
		},
		{
			err:              ErrFeedTimeout,
			expectedCode:     ErrorCodeFeedTimeout,
			expectedContains: "took too long",
		},
		{
			err:              ErrInvalidFeedFormat,
			expectedCode:     ErrorCodeInvalidFormat,
			expectedContains: "invalid format",
		},
		{
			err:              ErrNetworkError,
			expectedCode:     ErrorCodeNetworkError,
			expectedContains: "Unable to reach",
		},
		{
			err:              ErrSSRFBlocked,
			expectedCode:     ErrorCodeSSRFBlocked,
			expectedContains: "security reasons",
		},
		{
			err:              ErrDatabaseError,
			expectedCode:     ErrorCodeDatabaseError,
			expectedContains: "database error",
		},
	}

	for _, tc := range testCases {
		details := GetErrorDetails(tc.err)

		if details.ErrorCode != tc.expectedCode {
			t.Errorf("Expected error code '%s', got '%s' for error: %v",
				tc.expectedCode, details.ErrorCode, tc.err)
		}

		if !contains(details.Message, tc.expectedContains) {
			t.Errorf("Expected message to contain '%s', got '%s' for error: %v",
				tc.expectedContains, details.Message, tc.err)
		}
	}
}

// Helper function to check if string contains substring
func contains(s, substr string) bool {
	return len(s) >= len(substr) && (s == substr || len(s) > len(substr) && containsAtIndex(s, substr))
}

func containsAtIndex(s, substr string) bool {
	for i := 0; i <= len(s)-len(substr); i++ {
		if s[i:i+len(substr)] == substr {
			return true
		}
	}
	return false
}

// timeoutHTTPClient is a mock client that blocks until context is cancelled
type timeoutHTTPClient struct {
	requestReceived chan bool
}

func (m *timeoutHTTPClient) Do(req *http.Request) (*http.Response, error) {
	m.requestReceived <- true
	// Block until context is cancelled
	<-req.Context().Done()
	return nil, req.Context().Err()
}

// TestAddFeedForUserTimeout tests that the goroutine is cancelled on timeout
func TestAddFeedForUserTimeout(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()

	fs := NewFeedService(db, nil)

	// Create a mock HTTP client that hangs forever
	requestReceived := make(chan bool, 1)
	mockClient := &timeoutHTTPClient{
		requestReceived: requestReceived,
	}
	fs.SetHTTPClient(mockClient)

	// Run AddFeedForUser with any URL; because the mock client is set, skipValidation
	// is true and the first HTTP call (isValidFeed) blocks immediately on the mock.
	start := time.Now()
	feed, err := fs.AddFeedForUser(1, "https://slashdot.org/")
	duration := time.Since(start)

	// Verify it returned a timeout error
	if err == nil {
		t.Fatal("Expected timeout error, got nil")
	}
	if !errors.Is(err, ErrFeedTimeout) {
		t.Errorf("Expected ErrFeedTimeout, got: %v", err)
	}
	if feed != nil {
		t.Errorf("Expected nil feed on timeout, got: %v", feed)
	}

	// Verify timeout happened around 15 seconds (with some tolerance)
	if duration < 14*time.Second || duration > 17*time.Second {
		t.Errorf("Expected timeout around 15s, got: %v", duration)
	}

	// Verify the HTTP request was received (goroutine started)
	select {
	case <-requestReceived:
		// Good - request was made
	case <-time.After(1 * time.Second):
		t.Error("HTTP request was never made - goroutine didn't start")
	}
}

// redirectingMockClient routes every HTTP request to a local test server,
// rewriting scheme+host while preserving path and query. This lets tests use
// realistic domain names (e.g. "https://slashdot.org/") while keeping all
// traffic local.
type redirectingMockClient struct {
	server *httptest.Server
}

func (m *redirectingMockClient) Do(req *http.Request) (*http.Response, error) {
	serverURL, _ := url.Parse(m.server.URL)
	cloned := req.Clone(req.Context())
	cloned.URL.Scheme = serverURL.Scheme
	cloned.URL.Host = serverURL.Host
	return m.server.Client().Do(cloned)
}

// TestAddFeedForUserKnownSites verifies that slashdot.org, nytimes.com, and
// seattletimes.com can be subscribed to via standard feed discovery now that
// the hardcoded URL shortcuts have been removed. A redirecting mock client
// sends all HTTP traffic to a local test server so no real network calls are
// made.
func TestAddFeedForUserKnownSites(t *testing.T) {
	sampleRSS := `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>Test Feed</title>
    <description>A test feed</description>
    <link>https://example.com</link>
    <item>
      <title>Test Article</title>
      <link>https://example.com/article1</link>
      <description>Test content</description>
      <pubDate>Mon, 01 Jan 2024 12:00:00 GMT</pubDate>
    </item>
  </channel>
</rss>`

	// Mock server: /feed returns RSS, / returns HTML with feed link, everything else 404.
	mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/feed":
			w.Header().Set("Content-Type", "application/rss+xml")
			w.WriteHeader(http.StatusOK)
			if r.Method != http.MethodHead {
				_, _ = w.Write([]byte(sampleRSS))
			}
		case "/":
			w.Header().Set("Content-Type", "text/html")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`<html><head><link rel="alternate" type="application/rss+xml" href="/feed"></head></html>`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer mockServer.Close()

	sites := []struct {
		name  string
		input string // what a user would type
	}{
		{"slashdot.org", "https://slashdot.org/"},
		{"nytimes.com", "https://nytimes.com/"},
		{"seattletimes.com", "https://seattletimes.com/"},
	}

	for _, site := range sites {
		t.Run(site.name, func(t *testing.T) {
			db := setupTestDB(t)
			defer func() { _ = db.Close() }()

			fs := NewFeedService(db, nil)
			fs.SetHTTPClient(&redirectingMockClient{server: mockServer})

			user := &database.User{
				GoogleID: "test-known-site-" + site.name,
				Email:    "test-" + site.name + "@example.com",
				Name:     "Test User",
			}
			if err := db.CreateUser(user); err != nil {
				t.Fatalf("CreateUser: %v", err)
			}

			feed, err := fs.AddFeedForUser(user.ID, site.input)
			if err != nil {
				t.Fatalf("AddFeedForUser(%q): %v", site.input, err)
			}
			if feed == nil {
				t.Fatal("expected non-nil feed")
			}
			if feed.Title == "" {
				t.Error("expected non-empty feed title")
			}

			articles, err := db.GetArticles(feed.ID)
			if err != nil {
				t.Fatalf("GetArticles: %v", err)
			}
			if len(articles) == 0 {
				t.Error("expected at least one article after subscription")
			}

			// Verify unsubscribe works too
			if err := fs.UnsubscribeUserFromFeed(user.ID, feed.ID); err != nil {
				t.Fatalf("UnsubscribeUserFromFeed: %v", err)
			}
			userFeeds, err := db.GetUserFeeds(user.ID)
			if err != nil {
				t.Fatalf("GetUserFeeds: %v", err)
			}
			for _, uf := range userFeeds {
				if uf.ID == feed.ID {
					t.Error("feed still present after unsubscribe")
				}
			}
		})
	}
}

func TestFetchFeed_SizeLimit(t *testing.T) {
	t.Run("feed under size limit succeeds", func(t *testing.T) {
		// Create a small valid RSS feed (well under 10MB)
		smallFeed := `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>Small Feed</title>
    <description>A small test feed</description>
    <link>https://test.com</link>
    <item>
      <title>Test Article</title>
      <link>https://test.com/article1</link>
      <description>This is a test article.</description>
      <pubDate>Mon, 01 Jan 2023 12:00:00 GMT</pubDate>
    </item>
  </channel>
</rss>`

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/rss+xml")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(smallFeed))
		}))
		defer server.Close()

		db := setupTestDB(t)
		defer func() { _ = db.Close() }()
		service := NewFeedService(db, nil)
		service.SetHTTPClient(&mockHTTPClient{Server: server})

		feed, err := service.fetchFeed(context.Background(), server.URL)

		if err != nil {
			t.Fatalf("Expected no error for small feed, got: %v", err)
		}
		if feed == nil {
			t.Fatal("Expected feed data, got nil")
		}
		if feed.Title != "Small Feed" {
			t.Errorf("Expected title 'Small Feed', got: %s", feed.Title)
		}
	})

	t.Run("feed at size limit is rejected", func(t *testing.T) {
		// Create a feed exactly at maxFeedBodySize (10MB)
		const chunkSize = 1024 // 1KB chunks
		totalChunks := (maxFeedBodySize / chunkSize)

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/rss+xml")
			w.WriteHeader(http.StatusOK)

			// Write exactly maxFeedBodySize bytes
			chunk := make([]byte, chunkSize)
			for i := 0; i < chunkSize; i++ {
				chunk[i] = 'A'
			}

			for i := 0; i < totalChunks; i++ {
				_, _ = w.Write(chunk)
			}
		}))
		defer server.Close()

		db := setupTestDB(t)
		defer func() { _ = db.Close() }()
		service := NewFeedService(db, nil)
		service.SetHTTPClient(&mockHTTPClient{Server: server})

		feed, err := service.fetchFeed(context.Background(), server.URL)

		if err == nil {
			t.Fatal("Expected error for feed at size limit, got nil")
		}
		if !errors.Is(err, ErrInvalidFeedFormat) {
			t.Errorf("Expected ErrInvalidFeedFormat, got: %v", err)
		}
		if feed != nil {
			t.Errorf("Expected nil feed, got: %v", feed)
		}
	})

	t.Run("feed exceeding size limit is rejected", func(t *testing.T) {
		// Create a feed larger than maxFeedBodySize (10MB + 1KB)
		const chunkSize = 1024 // 1KB chunks
		totalChunks := (maxFeedBodySize / chunkSize) + 1

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/rss+xml")
			w.WriteHeader(http.StatusOK)

			// Write maxFeedBodySize + 1KB bytes
			chunk := make([]byte, chunkSize)
			for i := 0; i < chunkSize; i++ {
				chunk[i] = 'A'
			}

			for i := 0; i < totalChunks; i++ {
				_, _ = w.Write(chunk)
			}
		}))
		defer server.Close()

		db := setupTestDB(t)
		defer func() { _ = db.Close() }()
		service := NewFeedService(db, nil)
		service.SetHTTPClient(&mockHTTPClient{Server: server})

		feed, err := service.fetchFeed(context.Background(), server.URL)

		if err == nil {
			t.Fatal("Expected error for oversized feed, got nil")
		}
		if !errors.Is(err, ErrInvalidFeedFormat) {
			t.Errorf("Expected ErrInvalidFeedFormat, got: %v", err)
		}
		if feed != nil {
			t.Errorf("Expected nil feed, got: %v", feed)
		}
	})

	t.Run("feed just under size limit succeeds", func(t *testing.T) {
		// Create a feed just under maxFeedBodySize (9.9MB)
		const chunkSize = 1024                             // 1KB chunks
		totalChunks := (maxFeedBodySize / chunkSize) - 100 // Leave 100KB buffer

		// Start with a valid RSS feed structure
		rssHeader := `<?xml version="1.0" encoding="UTF-8"?>
<rss version="2.0">
  <channel>
    <title>Large Feed</title>
    <description>A large test feed</description>
    <link>https://test.com</link>
    <item>
      <title>Test Article</title>
      <link>https://test.com/article1</link>
      <description>`
		rssFooter := `</description>
      <pubDate>Mon, 01 Jan 2023 12:00:00 GMT</pubDate>
    </item>
  </channel>
</rss>`

		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/rss+xml")
			w.WriteHeader(http.StatusOK)

			// Write RSS header
			_, _ = w.Write([]byte(rssHeader))

			// Write padding content
			chunk := make([]byte, chunkSize)
			for i := 0; i < chunkSize; i++ {
				chunk[i] = 'A'
			}

			for i := 0; i < totalChunks; i++ {
				_, _ = w.Write(chunk)
			}

			// Write RSS footer
			_, _ = w.Write([]byte(rssFooter))
		}))
		defer server.Close()

		db := setupTestDB(t)
		defer func() { _ = db.Close() }()
		service := NewFeedService(db, nil)
		service.SetHTTPClient(&mockHTTPClient{Server: server})

		feed, err := service.fetchFeed(context.Background(), server.URL)

		if err != nil {
			t.Fatalf("Expected no error for large but valid feed, got: %v", err)
		}
		if feed == nil {
			t.Fatal("Expected feed data, got nil")
		}
		if feed.Title != "Large Feed" {
			t.Errorf("Expected title 'Large Feed', got: %s", feed.Title)
		}
	})
}

func TestFetchFeed_ConditionalRequest_304NotModified(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// Return 304 Not Modified if conditional headers are present
		if r.Header.Get("If-None-Match") != "" || r.Header.Get("If-Modified-Since") != "" {
			w.WriteHeader(http.StatusNotModified)
			return
		}
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel><title>Test</title></channel></rss>`))
	}))
	defer server.Close()

	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	service := NewFeedService(db, nil)
	service.SetHTTPClient(&mockHTTPClient{Server: server})

	opts := &FetchOptions{
		ETag:         `"abc123"`,
		LastModified: "Wed, 01 Jan 2025 00:00:00 GMT",
	}

	_, err := service.fetchFeed(context.Background(), server.URL, opts)
	if !errors.Is(err, ErrFeedNotModified) {
		t.Errorf("Expected ErrFeedNotModified, got: %v", err)
	}
}

func TestFetchFeed_ConditionalHeaders_Sent(t *testing.T) {
	var receivedETag, receivedLastModified string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedETag = r.Header.Get("If-None-Match")
		receivedLastModified = r.Header.Get("If-Modified-Since")
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel><title>Test</title></channel></rss>`))
	}))
	defer server.Close()

	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	service := NewFeedService(db, nil)
	service.SetHTTPClient(&mockHTTPClient{Server: server})

	etag := `"xyz789"`
	lastMod := "Thu, 15 Jan 2025 12:00:00 GMT"
	opts := &FetchOptions{
		ETag:         etag,
		LastModified: lastMod,
	}

	_, err := service.fetchFeed(context.Background(), server.URL, opts)
	if err != nil {
		t.Fatalf("fetchFeed failed: %v", err)
	}

	if receivedETag != etag {
		t.Errorf("Expected If-None-Match %q, got %q", etag, receivedETag)
	}
	if receivedLastModified != lastMod {
		t.Errorf("Expected If-Modified-Since %q, got %q", lastMod, receivedLastModified)
	}
}

func TestFetchFeed_ResponseCacheHeaders_Captured(t *testing.T) {
	respETag := `"response-etag-456"`
	respLastMod := "Fri, 10 Jan 2025 08:00:00 GMT"

	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("ETag", respETag)
		w.Header().Set("Last-Modified", respLastMod)
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel><title>Test Feed</title><description>A feed</description></channel></rss>`))
	}))
	defer server.Close()

	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	service := NewFeedService(db, nil)
	service.SetHTTPClient(&mockHTTPClient{Server: server})

	feedData, err := service.fetchFeed(context.Background(), server.URL)
	if err != nil {
		t.Fatalf("fetchFeed failed: %v", err)
	}

	if feedData.ResponseETag != respETag {
		t.Errorf("Expected ResponseETag %q, got %q", respETag, feedData.ResponseETag)
	}
	if feedData.ResponseLastModified != respLastMod {
		t.Errorf("Expected ResponseLastModified %q, got %q", respLastMod, feedData.ResponseLastModified)
	}
}

func TestFetchFeed_NilOptions_NoConditionalHeaders(t *testing.T) {
	var receivedETag, receivedLastModified string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		receivedETag = r.Header.Get("If-None-Match")
		receivedLastModified = r.Header.Get("If-Modified-Since")
		w.Header().Set("Content-Type", "application/xml")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`<?xml version="1.0"?><rss version="2.0"><channel><title>Test</title></channel></rss>`))
	}))
	defer server.Close()

	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	service := NewFeedService(db, nil)
	service.SetHTTPClient(&mockHTTPClient{Server: server})

	// Call without options (variadic empty)
	_, err := service.fetchFeed(context.Background(), server.URL)
	if err != nil {
		t.Fatalf("fetchFeed failed: %v", err)
	}

	if receivedETag != "" {
		t.Errorf("Expected no If-None-Match header, got %q", receivedETag)
	}
	if receivedLastModified != "" {
		t.Errorf("Expected no If-Modified-Since header, got %q", receivedLastModified)
	}
}

func TestGetCacheStats(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()

	fs := NewFeedService(db, nil)

	unread := fs.GetCacheStats()

	// A fresh cache should have zero hits and misses
	if unread.Hits != 0 || unread.Misses != 0 {
		t.Errorf("Expected zero unread stats, got hits=%d misses=%d", unread.Hits, unread.Misses)
	}

	// Create a test user so GetUserUnreadCounts can work
	user := &database.User{Email: "test@example.com", Name: "Test"}
	if err := db.CreateUser(user); err != nil {
		t.Fatalf("Failed to create test user: %v", err)
	}

	// Trigger a cache miss on unread cache
	_, _ = fs.GetUserUnreadCounts(user.ID, []database.Feed{})

	unread = fs.GetCacheStats()
	if unread.Misses != 1 {
		t.Errorf("Expected 1 unread miss after first lookup, got %d", unread.Misses)
	}

	// Second call should be a cache hit
	_, _ = fs.GetUserUnreadCounts(user.ID, []database.Feed{})

	unread = fs.GetCacheStats()
	if unread.Hits != 1 {
		t.Errorf("Expected 1 unread hit after second lookup, got %d", unread.Hits)
	}
}

// TestRefreshUserFeeds checks that a user-scoped refresh fetches only that
// user's feeds that are due for a check.
func TestRefreshUserFeeds(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()

	var mu sync.Mutex
	hits := map[string]int{}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		hits[r.URL.Path]++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/xml")
		_, _ = fmt.Fprintf(w, `<?xml version="1.0"?><rss version="2.0"><channel><title>T</title>
<item><title>Article at %s</title><link>https://example.com%s/1</link><guid>%s-1</guid></item>
</channel></rss>`, r.URL.Path, r.URL.Path, r.URL.Path)
	}))
	defer server.Close()

	fs := NewFeedService(db, nil)
	fs.SetHTTPClient(&mockHTTPClient{Server: server})

	now := time.Now()
	newUser := func(googleID string) *database.User {
		u := &database.User{GoogleID: googleID, Email: googleID + "@example.com", Name: googleID, CreatedAt: now}
		if err := db.CreateUser(u); err != nil {
			t.Fatalf("CreateUser: %v", err)
		}
		return u
	}
	newFeed := func(path string, lastChecked time.Time, subscriber *database.User) *database.Feed {
		f := &database.Feed{Title: path, URL: server.URL + path, CreatedAt: now, UpdatedAt: now, LastChecked: lastChecked}
		if err := db.AddFeed(f); err != nil {
			t.Fatalf("AddFeed: %v", err)
		}
		if err := db.SubscribeUserToFeed(subscriber.ID, f.ID); err != nil {
			t.Fatalf("SubscribeUserToFeed: %v", err)
		}
		return f
	}

	caller := newUser("caller")
	other := newUser("other")

	due := newFeed("/caller-due", time.Time{}, caller)
	newFeed("/caller-recent", now.Add(-time.Minute), caller)
	newFeed("/other-due", time.Time{}, other)

	if err := fs.RefreshUserFeeds(caller.ID); err != nil {
		t.Fatalf("RefreshUserFeeds: %v", err)
	}

	mu.Lock()
	defer mu.Unlock()
	if hits["/caller-due"] != 1 {
		t.Errorf("expected the caller's due feed to be fetched once, got %d", hits["/caller-due"])
	}
	if hits["/caller-recent"] != 0 {
		t.Errorf("a feed checked a minute ago should be skipped, got %d fetches", hits["/caller-recent"])
	}
	if hits["/other-due"] != 0 {
		t.Errorf("another user's feed must not be fetched, got %d fetches", hits["/other-due"])
	}

	articles, err := db.GetArticles(due.ID)
	if err != nil {
		t.Fatalf("GetArticles: %v", err)
	}
	if len(articles) != 1 {
		t.Errorf("expected 1 article saved for the due feed, got %d", len(articles))
	}
}

// TestRefreshUserFeedsDatabaseError checks that a failure loading the user's
// feeds is returned to the caller.
func TestRefreshUserFeedsDatabaseError(t *testing.T) {
	db := setupTestDB(t)
	fs := NewFeedService(db, nil)
	_ = db.Close()

	if err := fs.RefreshUserFeeds(1); err == nil {
		t.Error("expected an error when the user's feeds cannot be loaded")
	}
}

// TestAddedFeedDates verifies that both ways of creating a feed record when it
// was checked, and that it had content only if it arrived with articles.
func TestAddedFeedDates(t *testing.T) {
	const item = `<item><title>Test Article</title><link>https://example.com/1</link></item>`
	for name, items := range map[string]string{"with articles": item, "empty": ""} {
		t.Run(name, func(t *testing.T) {
			mockServer := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/rss+xml")
				_, _ = w.Write([]byte(`<rss version="2.0"><channel><title>Test Feed</title>` + items + `</channel></rss>`))
			}))
			defer mockServer.Close()

			db := setupTestDB(t)
			defer func() { _ = db.Close() }()
			user := &database.User{GoogleID: "test-dates", Email: "test-dates@example.com", Name: "Test User"}
			if err := db.CreateUser(user); err != nil {
				t.Fatalf("CreateUser: %v", err)
			}
			fs := NewFeedService(db, nil)
			fs.SetHTTPClient(&redirectingMockClient{server: mockServer})

			start := time.Now()
			added, err := fs.AddFeed("https://example.com/a.xml")
			if err != nil {
				t.Fatalf("AddFeed: %v", err)
			}
			addedForUser, err := fs.AddFeedForUser(user.ID, "https://example.com/b.xml")
			if err != nil {
				t.Fatalf("AddFeedForUser: %v", err)
			}

			for _, feed := range []*database.Feed{added, addedForUser} {
				stored, err := db.GetFeedByURL(feed.URL)
				if err != nil || stored == nil {
					t.Fatalf("GetFeedByURL(%s) = %v, %v", feed.URL, stored, err)
				}
				for _, f := range []*database.Feed{feed, stored} {
					if f.LastChecked.Before(start) || f.LastFetch.Before(start) {
						t.Errorf("%s: LastChecked %v, LastFetch %v, want after %v", f.URL, f.LastChecked, f.LastFetch, start)
					}
					if hadContent := !f.LastHadNewContent.Before(start); hadContent != (items != "") {
						t.Errorf("%s: LastHadNewContent = %v with items %q", f.URL, f.LastHadNewContent, items)
					}
				}
			}
		})
	}
}
