package services

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"log"
	"net/http"
	"net/url"
	"sort"
	"strings"
	"time"

	"github.com/jeffreyp/goread2/internal/cache"
	"github.com/jeffreyp/goread2/internal/database"
	"github.com/microcosm-cc/bluemonday"
	"golang.org/x/net/html"
	"golang.org/x/net/html/atom"
	"golang.org/x/net/html/charset"
	"golang.org/x/text/cases"
	"golang.org/x/text/encoding/charmap"
	"golang.org/x/text/language"
)

const (
	// maxFeedBodySize is the maximum size we'll read from a feed (10MB)
	// This prevents memory exhaustion and high bandwidth costs from malicious/broken feeds
	maxFeedBodySize = 10 * 1024 * 1024 // 10MB

	// opmlMaxDepth is the maximum nesting depth allowed in an OPML document.
	// Real-world OPML files are typically 2-3 levels deep; deeply nested documents
	// could cause stack exhaustion in recursive outline parsing.
	opmlMaxDepth = 50

	// opmlMaxElements is the maximum number of XML start elements allowed in an OPML
	// document. This bounds memory allocation from maliciously large flat documents.
	opmlMaxElements = 50_000
)

// HTTPClient interface for making HTTP requests (allows mocking in tests)
type HTTPClient interface {
	Do(req *http.Request) (*http.Response, error)
}

type FeedService struct {
	db           database.Database
	rateLimiter  *DomainRateLimiter
	urlValidator *URLValidator
	unreadCache  *cache.UnreadCache
	httpClient   HTTPClient // Optional: if nil, creates client using urlValidator
	htmlPolicy   *bluemonday.Policy
}

type RSS struct {
	XMLName xml.Name `xml:"rss"`
	Channel Channel  `xml:"channel"`
}

type RDF struct {
	XMLName xml.Name   `xml:"RDF"`
	Channel RDFChannel `xml:"channel"`
	Items   []RDFItem  `xml:"item"`
}

type RDFChannel struct {
	Title       string `xml:"title"`
	Description string `xml:"description"`
	Link        string `xml:"link"`
}

type RDFItem struct {
	Title       string `xml:"title"`
	Link        string `xml:"link"`
	Description string `xml:"description"`
	Date        string `xml:"date"`
	Creator     string `xml:"creator"`
}

type Atom struct {
	XMLName  xml.Name    `xml:"feed"`
	Title    string      `xml:"title"`
	Subtitle string      `xml:"subtitle"`
	Entries  []AtomEntry `xml:"entry"`
}

type Channel struct {
	Title       string `xml:"title"`
	Description string `xml:"description"`
	Items       []Item `xml:"item"`
}

type Item struct {
	Title       string `xml:"title"`
	Link        string `xml:"link"`
	Description string `xml:"description"`
	Author      string `xml:"author"`
	PubDate     string `xml:"pubDate"`
	Content     string `xml:"encoded"`
}

type AtomEntry struct {
	Title     string      `xml:"title"`
	Link      AtomLink    `xml:"link"`
	Summary   string      `xml:"summary"`
	Content   AtomContent `xml:"content"`
	Author    AtomAuthor  `xml:"author"`
	Published string      `xml:"published"`
	Updated   string      `xml:"updated"`
}

type AtomLink struct {
	Href string `xml:"href,attr"`
}

type AtomContent struct {
	Type    string `xml:"type,attr"`
	Content string `xml:",chardata"`
}

type AtomAuthor struct {
	Name string `xml:"name"`
}

// FetchOptions provides HTTP conditional request headers for bandwidth optimization
type FetchOptions struct {
	ETag         string
	LastModified string
}

// Unified feed data structure
type FeedData struct {
	Title                string
	Description          string
	Articles             []ArticleData
	ResponseETag         string // ETag from the HTTP response
	ResponseLastModified string // Last-Modified from the HTTP response
}

type ArticleData struct {
	Title       string
	Link        string
	Description string
	Content     string
	Author      string
	PublishedAt time.Time
}

// OPML structures for parsing OPML files
type OPML struct {
	XMLName xml.Name `xml:"opml"`
	Head    OPMLHead `xml:"head"`
	Body    OPMLBody `xml:"body"`
}

type OPMLHead struct {
	Title string `xml:"title"`
}

type OPMLBody struct {
	Outlines []OPMLOutline `xml:"outline"`
}

type OPMLOutline struct {
	Text    string        `xml:"text,attr"`
	Title   string        `xml:"title,attr"`
	Type    string        `xml:"type,attr"`
	XMLURL  string        `xml:"xmlUrl,attr"`
	HTMLURL string        `xml:"htmlUrl,attr"`
	Outline []OPMLOutline `xml:"outline"`
}

func NewFeedService(db database.Database, rateLimiter *DomainRateLimiter) *FeedService {
	// TTL exceeds the web client's 5-minute unread-count poll so that polls
	// hit the cache; read/unread changes update it incrementally.
	uc := cache.NewUnreadCache(15 * time.Minute)
	uc.SetMaxUsers(10000)

	return &FeedService{
		db:           db,
		rateLimiter:  rateLimiter,
		urlValidator: NewURLValidator(),
		unreadCache:  uc,
		htmlPolicy:   bluemonday.UGCPolicy(),
	}
}

// Start begins the background cache cleanup goroutines. The goroutines exit when ctx is cancelled.
func (fs *FeedService) Start(ctx context.Context) {
	fs.unreadCache.Start(ctx)
}

// SetHTTPClient sets a custom HTTP client for testing purposes
func (fs *FeedService) SetHTTPClient(client HTTPClient) {
	fs.httpClient = client
}

// newFeed returns the record for a feed that has just been fetched for the first
// time.
func newFeed(url string, data *FeedData) *database.Feed {
	now := time.Now()
	feed := &database.Feed{
		Title:                 data.Title,
		URL:                   url,
		Description:           data.Description,
		CreatedAt:             now,
		UpdatedAt:             now,
		LastFetch:             now,
		LastChecked:           now,
		AverageUpdateInterval: 0, // Will be calculated after first few updates
	}
	if len(data.Articles) > 0 {
		feed.LastHadNewContent = now
	}
	return feed
}

func (fs *FeedService) AddFeed(url string) (*database.Feed, error) {
	ctx := context.Background()
	feedData, err := fs.fetchFeed(ctx, url)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch feed: %w", err)
	}

	feed := newFeed(url, feedData)
	if err := fs.db.AddFeed(feed); err != nil {
		return nil, fmt.Errorf("failed to insert feed: %w", err)
	}

	if _, err := fs.saveArticlesFromFeed(feed.ID, feedData); err != nil {
		return nil, fmt.Errorf("failed to save articles: %w", err)
	}

	return feed, nil
}

func (fs *FeedService) GetFeeds() ([]database.Feed, error) {
	return fs.db.GetFeeds()
}

func (fs *FeedService) GetUserFeeds(userID int) ([]database.Feed, error) {
	return fs.db.GetUserFeeds(userID)
}

func (fs *FeedService) AddFeedForUser(userID int, inputURL string) (*database.Feed, error) {
	// Add overall timeout to prevent infinite hangs - reduced for better UX
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
	defer cancel()

	// Use a channel to handle timeout
	done := make(chan struct{})
	var result *database.Feed
	var resultErr error

	go func() {
		defer close(done)
		result, resultErr = fs.addFeedForUserInternal(ctx, userID, inputURL)
	}()

	select {
	case <-ctx.Done():
		return nil, fmt.Errorf("%w: %s", ErrFeedTimeout, inputURL)
	case <-done:
		return result, resultErr
	}
}

func (fs *FeedService) addFeedForUserInternal(ctx context.Context, userID int, inputURL string) (*database.Feed, error) {
	var discovery *FeedDiscovery
	if fs.httpClient != nil {
		discovery = NewFeedDiscoveryWithClient(fs.httpClient)
	} else {
		discovery = NewFeedDiscovery()
	}

	feedURLs, err := discovery.DiscoverFeedURL(ctx, inputURL)
	if err != nil {
		return nil, err
	}
	if len(feedURLs) == 0 {
		return nil, fmt.Errorf("%w: %s", ErrFeedNotFound, inputURL)
	}
	feedURL := feedURLs[0]

	// First check if feed already exists
	existingFeed, err := fs.db.GetFeedByURL(feedURL)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to check existing feed: %v", ErrDatabaseError, err)
	}

	if existingFeed == nil {
		// Feed doesn't exist, create it
		feedData, err := fs.fetchFeed(ctx, feedURL)
		if err != nil {
			// Errors from fetchFeed are already wrapped with custom types
			return nil, err
		}

		feed := newFeed(feedURL, feedData)
		if err := fs.db.AddFeed(feed); err != nil {
			return nil, fmt.Errorf("%w: failed to insert feed: %v", ErrDatabaseError, err)
		}

		// Get user's article limit preference for new feeds
		user, err := fs.db.GetUserByID(userID)
		if err != nil {
			return nil, fmt.Errorf("%w: failed to get user %d: %v", ErrDatabaseError, userID, err)
		}

		if _, err := fs.saveArticlesFromFeedWithLimit(feed.ID, feedData, user.MaxArticlesOnFeedAdd); err != nil {
			return nil, fmt.Errorf("%w: failed to save articles: %v", ErrDatabaseError, err)
		}

		existingFeed = feed
	}

	// Subscribe user to the feed FIRST
	if err := fs.db.SubscribeUserToFeed(userID, existingFeed.ID); err != nil {
		return nil, fmt.Errorf("%w: failed to subscribe user to feed: %v", ErrDatabaseError, err)
	}

	// Mark all articles in this feed as unread for the subscriber synchronously
	// This ensures unread counts are immediately accurate after feed addition
	if err := fs.markExistingArticlesAsUnreadForUser(userID, existingFeed.ID); err != nil {
		log.Printf("Failed to mark existing articles as unread for user %d, feed %d: %v", userID, existingFeed.ID, err)
		// Don't fail the entire operation, just log the error
	}

	// Invalidate caches since subscription changed
	fs.unreadCache.Invalidate(userID)

	return existingFeed, nil
}

func (fs *FeedService) DeleteFeed(id int) error {
	return fs.db.DeleteFeed(id)
}

func (fs *FeedService) UnsubscribeUserFromFeed(userID, feedID int) error {
	err := fs.db.UnsubscribeUserFromFeed(userID, feedID)
	if err != nil {
		return err
	}

	// Invalidate caches since subscription changed
	fs.unreadCache.Invalidate(userID)

	return nil
}

func (fs *FeedService) GetArticles(feedID int) ([]database.Article, error) {
	return fs.db.GetArticles(feedID)
}

func (fs *FeedService) GetUserArticles(userID int) ([]database.Article, error) {
	return fs.db.GetUserArticles(userID)
}

func (fs *FeedService) GetUserArticlesPaginated(userID int, limit int, cursor string, unreadOnly bool) (*database.ArticlePaginationResult, error) {
	return fs.db.GetUserArticlesPaginated(userID, limit, cursor, unreadOnly)
}

func (fs *FeedService) GetUserFeedArticles(userID, feedID int) ([]database.Article, error) {
	return fs.db.GetUserFeedArticles(userID, feedID)
}

func (fs *FeedService) GetUserFeedArticlesPaginated(userID, feedID int, limit int, cursor string, unreadOnly bool) (*database.ArticlePaginationResult, error) {
	return fs.db.GetUserFeedArticlesPaginated(userID, feedID, limit, cursor, unreadOnly)
}

func (fs *FeedService) GetUserStarredArticlesPaginated(userID, limit int, cursor string) (*database.ArticlePaginationResult, error) {
	return fs.db.GetUserStarredArticlesPaginated(userID, limit, cursor)
}

func (fs *FeedService) SearchUserArticlesPaginated(userID int, query string, limit int, cursor string) (*database.ArticlePaginationResult, error) {
	return fs.db.SearchUserArticlesPaginated(userID, query, limit, cursor)
}

func (fs *FeedService) GetArticleByID(userID, articleID int) (*database.Article, error) {
	return fs.db.GetArticleByID(userID, articleID)
}

// Legacy methods removed - use multi-user methods instead
// func (fs *FeedService) MarkRead(articleID int, isRead bool) error {
// 	return fmt.Errorf("deprecated: use MarkUserArticleRead instead")
// }

// func (fs *FeedService) ToggleStar(articleID int) error {
// 	return fmt.Errorf("deprecated: use ToggleUserArticleStar instead")
// }

func (fs *FeedService) MarkUserArticleRead(userID, articleID int, isRead bool, feedID int, wasRead bool) error {
	err := fs.db.MarkUserArticleRead(userID, articleID, isRead)
	if err != nil {
		return err
	}

	if feedID > 0 {
		fs.unreadCache.UpdateCount(userID, feedID, wasRead, isRead)
	} else {
		// feedID unknown: fall back to full invalidation
		fs.unreadCache.Invalidate(userID)
	}

	return nil
}

func (fs *FeedService) ToggleUserArticleStar(userID, articleID int) error {
	// Starring doesn't affect unread counts, so no cache invalidation needed
	return fs.db.ToggleUserArticleStar(userID, articleID)
}

func (fs *FeedService) MarkAllArticlesRead(userID int) (int, error) {
	count, err := fs.db.MarkAllUserArticlesRead(userID)
	if err != nil {
		return 0, fmt.Errorf("failed to mark articles as read: %w", err)
	}

	// Invalidate cache since unread counts changed
	fs.unreadCache.Invalidate(userID)

	return count, nil
}

func (fs *FeedService) GetUserUnreadCounts(userID int, userFeeds []database.Feed) (map[int]int, error) {
	// Try cache first for fast response
	if cached, hit := fs.unreadCache.Get(userID); hit {
		return cached, nil
	}

	// Cache miss - fetch from database
	unreadCounts, err := fs.db.GetUserUnreadCounts(userID)
	if err != nil {
		return nil, err
	}

	// Safety filter: only return counts for feeds that actually exist
	// This prevents orphaned data from corrupting the UI
	// userFeeds is now passed in as a parameter to avoid duplicate DB call

	// Create a map of valid feed IDs
	validFeedIDs := make(map[int]bool)
	for _, feed := range userFeeds {
		validFeedIDs[feed.ID] = true
	}

	// Filter out orphaned counts
	filteredCounts := make(map[int]int)
	for feedID, count := range unreadCounts {
		if validFeedIDs[feedID] {
			filteredCounts[feedID] = count
		} else {
			// Log orphaned data for debugging
			log.Printf("Warning: Filtered orphaned unread count for non-existent feed ID %d (%d articles)", feedID, count)
		}
	}

	// Store in cache for next time
	fs.unreadCache.Set(userID, filteredCounts)

	return filteredCounts, nil
}

// GetAccountStats returns account statistics, using cached unread counts when available
// to avoid re-running expensive per-feed queries on the Datastore backend.
func (fs *FeedService) GetAccountStats(userID int, userFeeds []database.Feed) (map[string]interface{}, error) {
	if cached, hit := fs.unreadCache.Get(userID); hit {
		totalUnread := 0
		activeFeeds := 0
		for _, count := range cached {
			totalUnread += count
			if count > 0 {
				activeFeeds++
			}
		}
		totalArticles, err := fs.db.GetTotalArticleCount(userID)
		if err != nil {
			return nil, err
		}
		return map[string]interface{}{
			"total_articles": totalArticles,
			"total_unread":   totalUnread,
			"active_feeds":   activeFeeds,
		}, nil
	}
	return fs.db.GetAccountStats(userID)
}

func (fs *FeedService) markExistingArticlesAsUnreadForUser(userID, feedID int) error {
	// Get user's preference for max articles on feed addition
	user, err := fs.db.GetUserByID(userID)
	if err != nil {
		return fmt.Errorf("failed to get user %d: %w", userID, err)
	}

	// Get all articles in this feed
	articles, err := fs.db.GetArticles(feedID)
	if err != nil {
		return fmt.Errorf("failed to get articles for feed %d: %w", feedID, err)
	}

	if len(articles) == 0 {
		return nil
	}

	// Limit articles based on user preference (0 means unlimited)
	articlesToMark := articles
	if user.MaxArticlesOnFeedAdd > 0 && len(articles) > user.MaxArticlesOnFeedAdd {
		// Sort by published date (most recent first) and take the limit
		// Articles should already be sorted by published_at DESC from GetArticles
		articlesToMark = articles[:user.MaxArticlesOnFeedAdd]
		log.Printf("User %d: Limited to %d most recent articles out of %d total for feed %d",
			userID, user.MaxArticlesOnFeedAdd, len(articles), feedID)
	}

	// Use batch insert for better performance
	return fs.db.BatchSetUserArticleStatus(userID, articlesToMark, false, false) // unread, unstarred
}

func (fs *FeedService) UpdateUserMaxArticlesOnFeedAdd(userID, maxArticles int) error {
	return fs.db.UpdateUserMaxArticlesOnFeedAdd(userID, maxArticles)
}

func (fs *FeedService) fetchFeed(ctx context.Context, url string, opts ...*FetchOptions) (*FeedData, error) {
	// Validate URL for SSRF protection (skip if using mock HTTP client for testing)
	if fs.httpClient == nil {
		if err := fs.urlValidator.ValidateURL(ctx, url); err != nil {
			if errors.Is(err, ErrSSRFBlocked) {
				return nil, fmt.Errorf("%w: %v", ErrSSRFBlocked, err)
			}
			return nil, fmt.Errorf("%w: %v", ErrInvalidURL, err)
		}
	}

	// Apply rate limiting if available (skip if using mock HTTP client for testing)
	if fs.rateLimiter != nil && fs.httpClient == nil {
		if !fs.rateLimiter.Allow(url) {
			// Rate limiting is a temporary network-related issue
			return nil, fmt.Errorf("%w: rate limited - too many requests to domain", ErrNetworkError)
		}
	}

	req, err := http.NewRequestWithContext(ctx, "GET", url, nil)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to create request: %v", ErrNetworkError, err)
	}
	req.Header.Set("User-Agent", "Mozilla/5.0 (compatible; GoRead/2.0)")

	// Add conditional request headers if options provided
	if len(opts) > 0 && opts[0] != nil {
		if opts[0].ETag != "" {
			req.Header.Set("If-None-Match", opts[0].ETag)
		}
		if opts[0].LastModified != "" {
			req.Header.Set("If-Modified-Since", opts[0].LastModified)
		}
	}

	// Use injected HTTP client if available, otherwise create secure client
	var client HTTPClient
	if fs.httpClient != nil {
		client = fs.httpClient
	} else {
		client = fs.urlValidator.CreateSecureHTTPClient(30 * time.Second)
	}
	resp, err := client.Do(req)
	if err != nil {
		// Network errors: DNS failures, connection errors, timeouts
		return nil, fmt.Errorf("%w: %v", ErrNetworkError, err)
	}
	defer func() { _ = resp.Body.Close() }()

	// Check HTTP status code
	if resp.StatusCode == http.StatusNotModified {
		return nil, ErrFeedNotModified
	}
	if resp.StatusCode == 404 {
		return nil, fmt.Errorf("%w: feed URL returned 404 Not Found", ErrFeedNotFound)
	}
	if resp.StatusCode >= 400 {
		return nil, fmt.Errorf("%w: feed URL returned HTTP %d", ErrNetworkError, resp.StatusCode)
	}

	// Limit the amount of data we'll read to prevent memory exhaustion and bandwidth costs
	limitedBody := io.LimitReader(resp.Body, maxFeedBodySize+1)
	body, err := io.ReadAll(limitedBody)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to read response body: %v", ErrNetworkError, err)
	}

	// Check if we hit the size limit
	if len(body) > maxFeedBodySize {
		return nil, fmt.Errorf("%w: feed exceeds maximum size of %d bytes", ErrInvalidFeedFormat, maxFeedBodySize)
	}

	// Handle character encoding conversion
	body, err = fs.convertToUTF8(body)
	if err != nil {
		return nil, fmt.Errorf("%w: failed to convert encoding: %v", ErrInvalidFeedFormat, err)
	}

	// Capture response cache headers for conditional requests
	responseETag := resp.Header.Get("ETag")
	responseLastModified := resp.Header.Get("Last-Modified")

	// Special handling for feeds with media namespace conflicts
	body = fs.preprocessXMLForMediaConflicts(body)

	// Try parsing as RSS 2.0 first
	var rss RSS
	if err := xml.Unmarshal(body, &rss); err == nil && rss.XMLName.Local == "rss" {
		feedData := fs.convertRSSToFeedData(&rss, url)
		feedData.ResponseETag = responseETag
		feedData.ResponseLastModified = responseLastModified
		return feedData, nil
	}

	// Try parsing as RDF/RSS 1.0
	var rdf RDF
	rdfErr := xml.Unmarshal(body, &rdf)
	if rdfErr == nil {
		if rdf.XMLName.Local == "RDF" {
			feedData := fs.convertRDFToFeedData(&rdf, url)
			feedData.ResponseETag = responseETag
			feedData.ResponseLastModified = responseLastModified
			return feedData, nil
		}
	}

	// Try parsing as Atom
	var atom Atom
	if err := xml.Unmarshal(body, &atom); err == nil && atom.XMLName.Local == "feed" {
		feedData := fs.convertAtomToFeedData(&atom, url)
		feedData.ResponseETag = responseETag
		feedData.ResponseLastModified = responseLastModified
		return feedData, nil
	}

	return nil, fmt.Errorf("%w: unsupported feed format or invalid XML", ErrInvalidFeedFormat)
}

// rssDateLayouts are the date layouts commonly seen in RSS pubDate fields,
// tried in order until one succeeds. RFC1123Z/RFC1123 cover the RFC 822
// formats mandated by the RSS 2.0 spec (numeric and named time zones);
// the rest accommodate common deviations feeds actually publish in
// practice (2-digit years, missing seconds, RFC3339).
var rssDateLayouts = []string{
	time.RFC1123Z,
	time.RFC1123,
	"Mon, 2 Jan 2006 15:04:05 -0700",
	"Mon, 2 Jan 2006 15:04:05 MST",
	"02 Jan 2006 15:04:05 -0700",
	"02 Jan 2006 15:04:05 MST",
	"Mon, 02 Jan 2006 15:04 -0700",
	"Mon, 02 Jan 06 15:04:05 -0700",
	time.RFC3339,
}

// rdfDateLayouts covers ISO 8601 variants seen in RDF/RSS 1.0 dc:date fields.
var rdfDateLayouts = []string{
	time.RFC3339,
	"2006-01-02T15:04:05",
	"2006-01-02",
}

// parseFeedDate tries each layout in order and returns the first successful
// parse, so a feed's real publish time is preserved even when it deviates
// from the single strictly-expected layout.
func parseFeedDate(value string, layouts []string) (time.Time, bool) {
	value = strings.TrimSpace(value)
	if value == "" {
		return time.Time{}, false
	}
	for _, layout := range layouts {
		if t, err := time.Parse(layout, value); err == nil {
			return t, true
		}
	}
	return time.Time{}, false
}

func (fs *FeedService) convertRSSToFeedData(rss *RSS, feedURL string) *FeedData {
	articles := make([]ArticleData, len(rss.Channel.Items))
	for i, item := range rss.Channel.Items {
		publishedAt, ok := parseFeedDate(item.PubDate, rssDateLayouts)
		if !ok {
			publishedAt = time.Now()
		}

		articleLink := fs.sanitizeArticleLink(item.Link, feedURL)
		articles[i] = ArticleData{
			Title:       fs.sanitizeArticleTitle(item.Title, item.Link, item.Description),
			Link:        articleLink,
			Description: fs.sanitizeArticleHTML(item.Description, articleLink, feedURL),
			Content:     fs.sanitizeArticleHTML(item.Content, articleLink, feedURL),
			Author:      item.Author,
			PublishedAt: publishedAt,
		}
	}

	return &FeedData{
		Title:       fs.enhanceFeedTitle(fs.cleanDuplicateTitle(rss.Channel.Title), feedURL),
		Description: rss.Channel.Description,
		Articles:    articles,
	}
}

func (fs *FeedService) convertRDFToFeedData(rdf *RDF, feedURL string) *FeedData {
	articles := make([]ArticleData, len(rdf.Items))
	for i, item := range rdf.Items {
		publishedAt, ok := parseFeedDate(item.Date, rdfDateLayouts)
		if !ok {
			publishedAt = time.Now()
		}

		articleLink := fs.sanitizeArticleLink(item.Link, feedURL)
		description := fs.sanitizeArticleHTML(item.Description, articleLink, feedURL)
		articles[i] = ArticleData{
			Title:       fs.sanitizeArticleTitle(item.Title, item.Link, item.Description),
			Link:        articleLink,
			Description: description,
			Content:     description, // RDF doesn't usually have separate content
			Author:      item.Creator,
			PublishedAt: publishedAt,
		}
	}

	return &FeedData{
		Title:       fs.enhanceFeedTitle(fs.cleanDuplicateTitle(rdf.Channel.Title), feedURL),
		Description: rdf.Channel.Description,
		Articles:    articles,
	}
}

func (fs *FeedService) convertAtomToFeedData(atom *Atom, feedURL string) *FeedData {
	articles := make([]ArticleData, len(atom.Entries))
	for i, entry := range atom.Entries {
		publishedAt, ok := parseFeedDate(entry.Published, rdfDateLayouts)
		if !ok {
			if updatedAt, updatedOk := parseFeedDate(entry.Updated, rdfDateLayouts); updatedOk {
				publishedAt = updatedAt
			} else {
				publishedAt = time.Now()
			}
		}

		content := entry.Content.Content
		if content == "" {
			content = entry.Summary
		}

		articleLink := fs.sanitizeArticleLink(entry.Link.Href, feedURL)
		articles[i] = ArticleData{
			Title:       fs.sanitizeArticleTitle(entry.Title, entry.Link.Href, entry.Summary),
			Link:        articleLink,
			Description: fs.sanitizeArticleHTML(entry.Summary, articleLink, feedURL),
			Content:     fs.sanitizeArticleHTML(content, articleLink, feedURL),
			Author:      entry.Author.Name,
			PublishedAt: publishedAt,
		}
	}

	description := atom.Subtitle
	if description == "" {
		description = atom.Title + " feed"
	}

	return &FeedData{
		Title:       fs.enhanceFeedTitle(fs.cleanDuplicateTitle(atom.Title), feedURL),
		Description: description,
		Articles:    articles,
	}
}

func (fs *FeedService) saveArticlesFromFeed(feedID int, feedData *FeedData) (int, error) {
	// Use unlimited (0) for backward compatibility
	return fs.saveArticlesFromFeedWithLimit(feedID, feedData, 0)
}

func (fs *FeedService) saveArticlesFromFeedWithLimit(feedID int, feedData *FeedData, maxArticles int) (int, error) {
	var savedCount int
	var errors []string

	// Sort articles by published date (most recent first) before applying limit
	articles := make([]ArticleData, len(feedData.Articles))
	copy(articles, feedData.Articles)
	sort.Slice(articles, func(i, j int) bool {
		return articles[i].PublishedAt.After(articles[j].PublishedAt)
	})

	// Apply article limit if specified (0 means unlimited)
	articlesToSave := articles
	if maxArticles > 0 && len(articles) > maxArticles {
		// Take the most recent articles (now properly sorted)
		articlesToSave = articles[:maxArticles]
		log.Printf("Feed %d: Limited to %d most recent articles out of %d total (user preference)",
			feedID, maxArticles, len(articles))
	}

	// Batch-check which URLs already exist so we skip them without an
	// individual Datastore query per article.
	urls := make([]string, 0, len(articlesToSave))
	for _, a := range articlesToSave {
		urls = append(urls, a.Link)
	}
	existingURLs, err := fs.db.FilterExistingArticleURLs(feedID, urls)
	if err != nil {
		log.Printf("Feed %d: batch URL check failed, falling back to per-article check: %v", feedID, err)
		existingURLs = map[string]bool{}
	}

	for _, articleData := range articlesToSave {
		if existingURLs[articleData.Link] {
			continue
		}
		article := &database.Article{
			FeedID:      feedID,
			Title:       articleData.Title,
			URL:         articleData.Link,
			Content:     articleData.Content,
			Description: articleData.Description,
			Author:      articleData.Author,
			PublishedAt: articleData.PublishedAt,
			CreatedAt:   time.Now(),
		}

		if err := fs.db.AddArticle(article); err != nil {
			errors = append(errors, fmt.Sprintf("Failed to save article '%s': %v", article.Title, err))
			continue // Continue processing other articles
		}
		savedCount++
	}

	if maxArticles > 0 && len(articles) > maxArticles {
		log.Printf("Feed %d: Saved %d/%d articles (limited by user preference to %d)",
			feedID, savedCount, len(articles), maxArticles)
	} else {
		log.Printf("Feed %d: Saved %d/%d articles", feedID, savedCount, len(articles))
	}

	if len(errors) > 0 {
		log.Printf("Feed %d: Errors saving %d articles: %v", feedID, len(errors), errors)
	}

	// Only return error if NO articles were saved
	if savedCount == 0 && len(articlesToSave) > 0 {
		return 0, fmt.Errorf("failed to save any articles from feed %d", feedID)
	}

	return savedCount, nil
}

func (fs *FeedService) RefreshFeeds() error {
	// Get all unique feeds from both global feeds and all user feeds
	globalFeeds, err := fs.GetFeeds()
	if err != nil {
		return err
	}

	// Also get all user feeds to ensure we refresh feeds that users are subscribed to
	allUserFeeds, err := fs.db.GetAllUserFeeds()
	if err != nil {
		allUserFeeds = []database.Feed{}
	}

	// Combine and deduplicate feeds by URL
	feedMap := make(map[string]database.Feed)

	// Add global feeds
	for _, feed := range globalFeeds {
		feedMap[feed.URL] = feed
	}

	// Add user feeds (will overwrite if same URL)
	for _, feed := range allUserFeeds {
		feedMap[feed.URL] = feed
	}

	feeds := make([]database.Feed, 0, len(feedMap))
	for _, feed := range feedMap {
		feeds = append(feeds, feed)
	}

	fs.refreshDueFeeds(feeds, "Feed refresh")
	return nil
}

// RefreshUserFeeds refreshes only the feeds userID subscribes to, skipping
// any that shouldCheckFeed says are not yet due. It backs the manual
// refresh endpoint, so a signed-in user cannot trigger the global refresh.
func (fs *FeedService) RefreshUserFeeds(userID int) error {
	feeds, err := fs.GetUserFeeds(userID)
	if err != nil {
		return err
	}

	fs.refreshDueFeeds(feeds, fmt.Sprintf("Feed refresh for user %d", userID))
	return nil
}

// refreshDueFeeds fetches each feed in feeds that is due for a check, saves
// new articles, and records the result. Per-feed failures are logged and do
// not stop the remaining feeds.
func (fs *FeedService) refreshDueFeeds(feeds []database.Feed, label string) {
	now := time.Now()
	checked := 0
	skipped := 0
	hasNewContent := 0
	notModified := 0

	for _, feed := range feeds {
		// Smart feed prioritization: only check feeds that are due
		if !fs.shouldCheckFeed(feed, now) {
			skipped++
			continue
		}

		// Build conditional request options from stored cache headers
		var fetchOpts *FetchOptions
		if feed.ETag != "" || feed.LastModified != "" {
			fetchOpts = &FetchOptions{
				ETag:         feed.ETag,
				LastModified: feed.LastModified,
			}
		}

		// Fetch and save articles
		ctx := context.Background()
		feedData, err := fs.fetchFeed(ctx, feed.URL, fetchOpts)
		checked++

		// Update last_checked regardless of success/failure
		feed.LastChecked = now

		if errors.Is(err, ErrFeedNotModified) {
			notModified++
			_ = fs.updateFeedTracking(feed, false)
			continue
		}

		if err != nil {
			log.Printf("Failed to fetch feed %s: %v", feed.URL, err)
			_ = fs.updateFeedTracking(feed, false)
			continue
		}

		// Save articles and get count of newly saved articles
		savedCount, err := fs.saveArticlesFromFeed(feed.ID, feedData)
		if err != nil {
			log.Printf("Failed to save articles from feed %s: %v", feed.URL, err)
			_ = fs.updateFeedTracking(feed, false)
			continue
		}

		// Check if there are new articles based on saved count
		hadNewContent := savedCount > 0

		if hadNewContent {
			hasNewContent++
		}

		// Resolve cache headers: use new values from response, else keep existing.
		etag := feed.ETag
		lastModified := feed.LastModified
		if feedData.ResponseETag != "" {
			etag = feedData.ResponseETag
		}
		if feedData.ResponseLastModified != "" {
			lastModified = feedData.ResponseLastModified
		}

		// Write all tracking fields in a single database call (was 2-3 separate writes).
		_ = fs.updateFeedAfterRefreshSuccess(feed, hadNewContent, now, etag, lastModified)
	}

	log.Printf("%s complete: checked=%d, skipped=%d, not_modified=%d, had_new_content=%d", label, checked, skipped, notModified, hasNewContent)
}

// shouldCheckFeed determines if a feed should be checked based on smart prioritization
func (fs *FeedService) shouldCheckFeed(feed database.Feed, now time.Time) bool {
	// Always check feeds that have never been checked
	if feed.LastChecked.IsZero() {
		return true
	}

	// Calculate time since last check
	timeSinceLastCheck := now.Sub(feed.LastChecked)

	// If we have historical data about update frequency, use it
	if feed.AverageUpdateInterval > 0 {
		// Check if it's been at least 50% of the average update interval
		// This ensures we don't miss updates while avoiding excessive checks
		checkInterval := time.Duration(feed.AverageUpdateInterval) * time.Second / 2
		if timeSinceLastCheck >= checkInterval {
			return true
		}
	} else {
		// No historical data: use conservative defaults based on last activity
		if !feed.LastHadNewContent.IsZero() {
			timeSinceNewContent := now.Sub(feed.LastHadNewContent)

			// If feed had new content recently (< 1 week), check more frequently
			if timeSinceNewContent < 7*24*time.Hour {
				return timeSinceLastCheck >= 30*time.Minute
			}

			// If feed had new content in the last month, check every hour
			if timeSinceNewContent < 30*24*time.Hour {
				return timeSinceLastCheck >= 1*time.Hour
			}

			// If feed hasn't updated in months, check less frequently (every 6 hours)
			return timeSinceLastCheck >= 6*time.Hour
		}

		// Never seen new content: check every hour initially
		return timeSinceLastCheck >= 1*time.Hour
	}

	return false
}

// updateFeedTracking updates the smart tracking fields for a feed.
// Used for error and not-modified cases where only tracking fields need updating.
func (fs *FeedService) updateFeedTracking(feed database.Feed, hadNewContent bool) error {
	now := time.Now()
	lastHadNewContent := feed.LastHadNewContent

	// Update last_had_new_content if there was new content
	if hadNewContent {
		// Calculate new average update interval
		if !feed.LastHadNewContent.IsZero() {
			intervalSeconds := int(now.Sub(feed.LastHadNewContent).Seconds())

			// Update running average (weighted: 70% old, 30% new)
			if feed.AverageUpdateInterval > 0 {
				feed.AverageUpdateInterval = (feed.AverageUpdateInterval*7 + intervalSeconds*3) / 10
			} else {
				feed.AverageUpdateInterval = intervalSeconds
			}
		}

		lastHadNewContent = now
	}

	// Update the feed tracking in database
	return fs.db.UpdateFeedTracking(feed.ID, now, lastHadNewContent, feed.AverageUpdateInterval)
}

// updateFeedAfterRefreshSuccess consolidates all post-refresh writes (tracking fields,
// last_fetch, and cache headers) into a single database call, replacing three separate
// Get+Put round-trips with one.
func (fs *FeedService) updateFeedAfterRefreshSuccess(feed database.Feed, hadNewContent bool, lastFetch time.Time, etag, lastModified string) error {
	now := time.Now()
	lastHadNewContent := feed.LastHadNewContent

	if hadNewContent {
		if !feed.LastHadNewContent.IsZero() {
			intervalSeconds := int(now.Sub(feed.LastHadNewContent).Seconds())
			if feed.AverageUpdateInterval > 0 {
				feed.AverageUpdateInterval = (feed.AverageUpdateInterval*7 + intervalSeconds*3) / 10
			} else {
				feed.AverageUpdateInterval = intervalSeconds
			}
		}
		lastHadNewContent = now
	}

	return fs.db.UpdateFeedAfterRefresh(
		feed.ID, now, lastHadNewContent, feed.AverageUpdateInterval,
		lastFetch, etag, lastModified,
	)
}

// validateOPMLComplexity streams XML tokens to detect deeply nested or excessively large
// documents before full parsing. This guards against XML DoS (deep recursion, huge element counts).
func validateOPMLComplexity(data []byte) error {
	dec := newOPMLDecoder(data)
	depth, elements := 0, 0
	for {
		tok, err := dec.Token()
		if err == io.EOF {
			break
		}
		if err != nil {
			return fmt.Errorf("%w: %v", ErrInvalidOPML, err)
		}
		switch tok.(type) {
		case xml.StartElement:
			depth++
			elements++
			if depth > opmlMaxDepth {
				return fmt.Errorf("%w: nesting depth exceeds maximum of %d", ErrOPMLTooComplex, opmlMaxDepth)
			}
			if elements > opmlMaxElements {
				return fmt.Errorf("%w: element count exceeds maximum of %d", ErrOPMLTooComplex, opmlMaxElements)
			}
		case xml.EndElement:
			depth--
		}
	}
	return nil
}

// newOPMLDecoder returns an XML decoder that converts the encoding the file
// declares to UTF-8, the only one encoding/xml reads by itself. It accepts one
// such declaration: each adds another converter around the rest of the file, so
// a file repeating them could exhaust memory without nearing the element limit.
func newOPMLDecoder(data []byte) *xml.Decoder {
	dec := xml.NewDecoder(bytes.NewReader(data))
	converted := false
	dec.CharsetReader = func(label string, input io.Reader) (io.Reader, error) {
		if converted {
			return nil, errors.New("more than one encoding declaration")
		}
		converted = true
		return charset.NewReaderLabel(label, input)
	}
	return dec
}

// parseOPML checks and parses an import file. A failure wraps ErrInvalidOPML
// or ErrOPMLTooComplex, since both are the file's fault and not the server's.
func parseOPML(data []byte) (*OPML, error) {
	if err := validateOPMLComplexity(data); err != nil {
		return nil, err
	}
	var opml OPML
	if err := newOPMLDecoder(data).Decode(&opml); err != nil {
		return nil, fmt.Errorf("%w: %v", ErrInvalidOPML, err)
	}
	return &opml, nil
}

func (fs *FeedService) ImportOPML(userID int, opmlData []byte) (int, error) {
	opml, err := parseOPML(opmlData)
	if err != nil {
		return 0, err
	}

	importedCount := 0
	feeds := deduplicateFeedURLs(fs.extractFeedsFromOutlines(opml.Body.Outlines))

	for _, feedURL := range feeds {
		_, err := fs.AddFeedForUser(userID, feedURL)
		if err != nil {
			// Log error but continue with other feeds
			log.Printf("Failed to import feed %s: %v", feedURL, err)
			continue
		}

		importedCount++
	}

	return importedCount, nil
}

// ImportOPMLWithLimits imports OPML feeds while respecting subscription limits
func (fs *FeedService) ImportOPMLWithLimits(userID int, opmlData []byte, subscriptionService *SubscriptionService) (int, error) {
	opml, err := parseOPML(opmlData)
	if err != nil {
		return 0, err
	}

	// Build a set of the user's existing feed URLs to skip duplicate quota checks
	existingFeeds, err := fs.db.GetUserFeeds(userID)
	if err != nil {
		return 0, fmt.Errorf("failed to get existing feeds: %w", err)
	}
	existingURLs := make(map[string]bool, len(existingFeeds))
	for _, f := range existingFeeds {
		existingURLs[f.URL] = true
	}

	feeds := deduplicateFeedURLs(fs.extractFeedsFromOutlines(opml.Body.Outlines))
	importedCount := 0

	for _, feedURL := range feeds {
		// Skip feeds the user is already subscribed to — no quota consumed
		if existingURLs[feedURL] {
			continue
		}

		// Check if user can add more feeds before each new import
		if err := subscriptionService.CanUserAddFeed(userID); err != nil {
			// Return partial import count and the error
			return importedCount, err
		}

		_, err := fs.AddFeedForUser(userID, feedURL)
		if err != nil {
			// Log error but continue with other feeds
			log.Printf("Failed to import feed %s: %v", feedURL, err)
			continue
		}

		importedCount++
		existingURLs[feedURL] = true // track newly added feeds within this import
	}

	return importedCount, nil
}

// deduplicateFeedURLs removes empty strings and duplicate URLs, preserving order.
func deduplicateFeedURLs(urls []string) []string {
	seen := make(map[string]bool, len(urls))
	out := make([]string, 0, len(urls))
	for _, u := range urls {
		if u != "" && !seen[u] {
			seen[u] = true
			out = append(out, u)
		}
	}
	return out
}

func (fs *FeedService) extractFeedsFromOutlines(outlines []OPMLOutline) []string {
	var feeds []string

	for _, outline := range outlines {
		// If this outline has a feed URL, add it
		if outline.XMLURL != "" {
			feeds = append(feeds, outline.XMLURL)
		}

		// Recursively process nested outlines (folders)
		if len(outline.Outline) > 0 {
			nestedFeeds := fs.extractFeedsFromOutlines(outline.Outline)
			feeds = append(feeds, nestedFeeds...)
		}
	}

	return feeds
}

// ExportOPML generates an OPML XML document containing all of a user's feed subscriptions
func (fs *FeedService) ExportOPML(userID int) ([]byte, error) {
	// Get all user's feeds
	feeds, err := fs.db.GetUserFeeds(userID)
	if err != nil {
		return nil, fmt.Errorf("failed to get user feeds: %w", err)
	}

	// Build OPML structure
	opml := OPML{
		Head: OPMLHead{
			Title: "GoRead2 Subscriptions",
		},
		Body: OPMLBody{
			Outlines: make([]OPMLOutline, 0, len(feeds)),
		},
	}

	// Convert each feed to an OPML outline
	for _, feed := range feeds {
		outline := OPMLOutline{
			Type:    "rss",
			Text:    feed.Title,
			Title:   feed.Title,
			XMLURL:  feed.URL,
			HTMLURL: feed.URL, // Using feed URL as HTML URL since we don't store separate HTML URLs
		}
		opml.Body.Outlines = append(opml.Body.Outlines, outline)
	}

	// Marshal to XML with proper formatting
	xmlData, err := xml.MarshalIndent(opml, "", "  ")
	if err != nil {
		return nil, fmt.Errorf("failed to marshal OPML: %w", err)
	}

	// Add XML header
	result := []byte(xml.Header + string(xmlData))
	return result, nil
}

func (fs *FeedService) cleanDuplicateTitle(title string) string {
	title = strings.TrimSpace(title)

	// Split title into words
	words := strings.Fields(title)
	if len(words) <= 1 {
		return title
	}

	// Check if the title is a simple duplication (first half == second half)
	halfLength := len(words) / 2
	if len(words)%2 == 0 && halfLength > 0 {
		firstHalf := strings.Join(words[:halfLength], " ")
		secondHalf := strings.Join(words[halfLength:], " ")

		if firstHalf == secondHalf {
			return firstHalf
		}
	}

	return title
}

func (fs *FeedService) enhanceFeedTitle(title, feedURL string) string {
	title = strings.TrimSpace(title)

	// Skip enhancement if title is already descriptive (more than 1 word and doesn't look generic)
	words := strings.Fields(title)
	if len(words) > 1 {
		return title
	}

	// Check for generic single-word titles that could be enhanced
	genericTitles := map[string]bool{
		"blog":    true,
		"feed":    true,
		"rss":     true,
		"news":    true,
		"posts":   true,
		"updates": true,
	}

	if !genericTitles[strings.ToLower(title)] {
		return title
	}

	// Extract domain from feed URL for enhancement
	u, err := url.Parse(feedURL)
	if err != nil {
		return title
	}

	domain := u.Hostname()
	if domain != "" {
		// Remove www. prefix for cleaner display
		domain = strings.TrimPrefix(domain, "www.")
		return domain
	}

	return title
}

func (fs *FeedService) sanitizeArticleTitle(title, link, description string) string {
	// Remove excessive whitespace and trim
	title = strings.TrimSpace(title)

	// If title is empty, try to generate one from other sources
	if title == "" {
		return fs.generateFallbackTitle(link, description)
	}

	// Check if title looks like a filename, URL fragment, or other non-title content
	if fs.isInvalidTitle(title) {
		fallback := fs.generateFallbackTitle(link, description)
		if fallback != "" {
			log.Printf("Replacing invalid title '%s' with fallback: '%s'", title, fallback)
			return fallback
		}
	}

	// Clean up the title
	title = fs.cleanTitle(title)

	return title
}

// sanitizeArticleLink resolves an article link against the feed's own URL
// (so relative and scheme-relative links become usable absolute links) and
// rejects the result unless it's an absolute http(s) URL. Feed content is
// attacker-controlled, so this also stops a malicious feed from storing a
// javascript: URI or other non-http(s) scheme that a client might later
// render into a clickable link.
func (fs *FeedService) sanitizeArticleLink(link, feedURL string) string {
	link = strings.TrimSpace(link)
	if link == "" {
		return ""
	}
	base, err := url.Parse(feedURL)
	if err != nil {
		return ""
	}
	ref, err := url.Parse(link)
	if err != nil {
		return ""
	}
	resolved := base.ResolveReference(ref)
	if (resolved.Scheme != "http" && resolved.Scheme != "https") || resolved.Host == "" {
		return ""
	}
	return resolved.String()
}

func (fs *FeedService) isInvalidTitle(title string) bool {
	title = strings.ToLower(strings.TrimSpace(title))

	// Check for patterns that suggest this isn't a real title
	invalidPatterns := []string{
		// File extensions
		".jpg", ".jpeg", ".png", ".gif", ".pdf", ".doc", ".docx",
		// Common filename patterns
		"-v2-", "_v2_", "(2)", "(3)", "(4)",
		// URL-like patterns
		"http://", "https://", "www.",
		// Generic short codes
		"temp", "tmp", "test", "draft",
	}

	for _, pattern := range invalidPatterns {
		if strings.Contains(title, pattern) {
			return true
		}
	}

	// Check if title is suspiciously short and contains mostly non-letter characters
	if len(title) < 15 {
		letterCount := 0
		for _, r := range title {
			if (r >= 'a' && r <= 'z') || (r >= 'A' && r <= 'Z') {
				letterCount++
			}
		}
		// If less than 50% letters, it's likely not a real title
		if float64(letterCount)/float64(len(title)) < 0.5 {
			return true
		}
	}

	// Check for very short titles that look like codes or fragments
	if len(title) < 12 {
		// Count meaningful words (more than 2 characters)
		words := strings.Fields(title)
		meaningfulWords := 0
		for _, word := range words {
			if len(word) > 2 {
				meaningfulWords++
			}
		}
		// If no meaningful words, it's probably not a real title
		if meaningfulWords == 0 {
			return true
		}
	}

	return false
}

func (fs *FeedService) generateFallbackTitle(link, description string) string {
	// Try to use first sentence of description first (better for social media posts)
	if description != "" {
		description = strings.TrimSpace(description)
		// Strip HTML tags from description for better title extraction
		description = fs.stripHTMLTags(description)
		description = strings.TrimSpace(description)

		if len(description) > 10 {
			// Find first sentence or take first 80 characters
			if dotIndex := strings.Index(description, ". "); dotIndex > 10 && dotIndex < 80 {
				return description[:dotIndex]
			}
			if len(description) > 80 {
				return description[:77] + "..."
			}
			return description
		}
	}

	// Try to extract a meaningful title from the URL
	if link != "" {
		if u, err := url.Parse(link); err == nil {
			path := strings.TrimPrefix(u.Path, "/")
			// Remove file extensions and URL encoding
			path = strings.TrimSuffix(path, "/")
			if lastSlash := strings.LastIndex(path, "/"); lastSlash != -1 {
				path = path[lastSlash+1:]
			}

			// Skip if path looks like a numeric ID (common in Mastodon, social media)
			isNumeric := true
			for _, r := range path {
				if r < '0' || r > '9' {
					isNumeric = false
					break
				}
			}
			if isNumeric {
				return "Untitled Article"
			}

			// Clean up the path to make it more readable
			path = strings.ReplaceAll(path, "-", " ")
			path = strings.ReplaceAll(path, "_", " ")
			caser := cases.Title(language.English)
			path = caser.String(strings.ToLower(path))
			if len(path) > 5 && len(path) < 100 {
				return path
			}
		}
	}

	return "Untitled Article"
}

func (fs *FeedService) sanitizeHTML(s string) string {
	return fs.htmlPolicy.Sanitize(s)
}

// sanitizeArticleHTML sanitizes article HTML and then resolves any
// root-relative or path-relative "src"/"href" attributes against base
// (the article's own link, falling back to the feed's URL). Feeds commonly
// emit content with URLs that are relative to the site's own pages (e.g.
// Jekyll/Atom feeds use "xml:base" for exactly this); left unresolved,
// those URLs instead resolve against GoRead2's own origin once rendered
// in the browser, breaking embedded images and links.
func (fs *FeedService) sanitizeArticleHTML(s, articleLink, feedURL string) string {
	sanitized := fs.sanitizeHTML(s)
	base := articleLink
	if base == "" {
		base = feedURL
	}
	return fs.resolveContentURLs(sanitized, base)
}

// resolveContentURLs rewrites relative "src" attributes on <img>/<source>
// and "href" attributes on <a>/<area> within htmlContent into absolute
// URLs, resolved against base. htmlContent is expected to already be
// sanitized; on any parse failure the original content is returned as-is
// rather than losing it.
func (fs *FeedService) resolveContentURLs(htmlContent, base string) string {
	if htmlContent == "" || base == "" {
		return htmlContent
	}
	baseURL, err := url.Parse(base)
	if err != nil || baseURL.Scheme == "" || baseURL.Host == "" {
		return htmlContent
	}

	context := &html.Node{Type: html.ElementNode, Data: "body", DataAtom: atom.Body}
	nodes, err := html.ParseFragment(strings.NewReader(htmlContent), context)
	if err != nil {
		return htmlContent
	}

	resolveAttr := func(n *html.Node, attrName string) {
		for i, attr := range n.Attr {
			if attr.Key != attrName {
				continue
			}
			ref, err := url.Parse(attr.Val)
			if err != nil || ref.IsAbs() {
				continue
			}
			n.Attr[i].Val = baseURL.ResolveReference(ref).String()
		}
	}

	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.ElementNode {
			switch n.Data {
			case "img", "source":
				resolveAttr(n, "src")
			case "a", "area":
				resolveAttr(n, "href")
			}
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	for _, n := range nodes {
		walk(n)
	}

	var buf strings.Builder
	for _, n := range nodes {
		if err := html.Render(&buf, n); err != nil {
			return htmlContent
		}
	}
	return buf.String()
}

func (fs *FeedService) stripHTMLTags(s string) string {
	doc, err := html.Parse(strings.NewReader(s))
	if err != nil {
		// Fall back to returning the raw string rather than losing content entirely.
		return s
	}
	var buf strings.Builder
	var walk func(*html.Node)
	walk = func(n *html.Node) {
		if n.Type == html.TextNode {
			buf.WriteString(n.Data)
		}
		for c := n.FirstChild; c != nil; c = c.NextSibling {
			walk(c)
		}
	}
	walk(doc)
	return strings.TrimSpace(buf.String())
}

func (fs *FeedService) cleanTitle(title string) string {
	// Remove HTML tags if any
	title = strings.ReplaceAll(title, "<", "&lt;")
	title = strings.ReplaceAll(title, ">", "&gt;")

	// Normalize whitespace
	title = strings.Join(strings.Fields(title), " ")

	// Limit length to reasonable bounds
	if len(title) > 200 {
		title = title[:197] + "..."
	}

	return title
}

func (fs *FeedService) preprocessXMLForMediaConflicts(body []byte) []byte {
	content := string(body)

	// Replace media:title, media:description and media:content tags to prevent
	// namespace conflicts. Go's encoding/xml matches struct field tags like
	// xml:"content" against an element's local name regardless of namespace,
	// so a trailing <media:content .../> (added by, e.g., jekyll-feed on every
	// Atom entry) silently overwrites the real <content> element that was
	// already decoded into AtomEntry.Content, wiping out the article body.
	content = strings.ReplaceAll(content, "<media:title>", "<media-title>")
	content = strings.ReplaceAll(content, "</media:title>", "</media-title>")
	content = strings.ReplaceAll(content, "<media:description", "<media-description")
	content = strings.ReplaceAll(content, "</media:description>", "</media-description>")
	content = strings.ReplaceAll(content, "<media:content", "<media-content")
	content = strings.ReplaceAll(content, "</media:content>", "</media-content>")

	return []byte(content)
}

// GetCacheStats returns statistics from the unread count cache.
func (fs *FeedService) GetCacheStats() cache.CacheStats {
	return fs.unreadCache.GetStats()
}

func (fs *FeedService) convertToUTF8(body []byte) ([]byte, error) {
	// Check if content declares a specific encoding
	content := string(body)
	if strings.Contains(content, "encoding=\"ISO-8859-1\"") || strings.Contains(content, "encoding='ISO-8859-1'") {
		// Convert from ISO-8859-1 to UTF-8
		decoder := charmap.ISO8859_1.NewDecoder()
		utf8Content, err := decoder.Bytes(body)
		if err != nil {
			return nil, fmt.Errorf("failed to convert ISO-8859-1 to UTF-8: %w", err)
		}

		// Replace the encoding declaration in the XML
		utf8String := string(utf8Content)
		utf8String = strings.Replace(utf8String, "encoding=\"ISO-8859-1\"", "encoding=\"UTF-8\"", 1)
		utf8String = strings.Replace(utf8String, "encoding='ISO-8859-1'", "encoding='UTF-8'", 1)

		return []byte(utf8String), nil
	}

	// If no special encoding, return as-is
	return body, nil
}
