package database

import (
	"context"
	"errors"
	"fmt"
	"log"
	"sort"
	"time"

	"cloud.google.com/go/datastore"
	"cloud.google.com/go/datastore/apiv1/datastorepb"
	"golang.org/x/sync/errgroup"
	"google.golang.org/api/iterator"
)

const (
	// datastoreTimeout is the default timeout for all Datastore operations
	// This prevents operations from hanging indefinitely in production
	datastoreTimeout = 30 * time.Second

	// maxArticlesPerFeed limits memory usage when paginating across multiple feeds
	// This prevents OOM errors when users subscribe to many active feeds
	// With this limit, even 1000 feeds would only load ~200KB of articles
	maxArticlesPerFeed = 200

	// maxScannedArticleRefs and maxPaginationRounds bound the work of one
	// page request. When an unread-only scan passes this many read articles
	// without filling the page, it returns a short page with a cursor.
	maxScannedArticleRefs = 1000
	maxPaginationRounds   = 10

	// maxTiedArticleRefs caps how many articles sharing one publish time a
	// pagination round reads from a single feed.
	maxTiedArticleRefs = 500

	// unreadStatusChunk is how many candidates an unread-only scan checks
	// per UserArticle GetMulti.
	unreadStatusChunk = 100

	// maxConcurrentFeedProjections bounds how many per-feed projection
	// queries run at once in projectArticleRefs. High enough that a user
	// with dozens of feeds pays only one or two round trips per page, low
	// enough to avoid overwhelming Datastore with one request's fan-out.
	maxConcurrentFeedProjections = 25

	// unreadCountWindowDays is the lookback window for unread count queries.
	// Articles older than this are excluded from badge counts to cap read costs.
	unreadCountWindowDays = 90

	// slowQueryThreshold is the minimum duration before a datastore operation is logged as slow.
	slowQueryThreshold = 200 * time.Millisecond
)

// logSlowQuery logs a warning when a datastore operation exceeds slowQueryThreshold.
// Usage: defer logSlowQuery("OperationName", time.Now())
func logSlowQuery(op string, start time.Time) {
	if d := time.Since(start); d > slowQueryThreshold {
		log.Printf("[datastore slow] %s took %v", op, d)
	}
}

type DatastoreDB struct {
	client    *datastore.Client
	projectID string

	userFeeds *userFeedsCache
	titles    *titleCache

	// beforeUserPut, if set, runs in updateUser between reading and writing
	// the User entity. Tests use it to start a delete mid-update.
	beforeUserPut func()
}

// newDatastoreContext creates a new context with the standard Datastore timeout
func newDatastoreContext() (context.Context, context.CancelFunc) {
	return context.WithTimeout(context.Background(), datastoreTimeout)
}

type UserEntity struct {
	ID                   int64     `datastore:"-"`
	GoogleID             string    `datastore:"google_id"`
	Email                string    `datastore:"email"`
	Name                 string    `datastore:"name"`
	Avatar               string    `datastore:"avatar"`
	CreatedAt            time.Time `datastore:"created_at"`
	SubscriptionStatus   string    `datastore:"subscription_status"`
	SubscriptionID       string    `datastore:"subscription_id"`
	TrialEndsAt          time.Time `datastore:"trial_ends_at"`
	LastPaymentDate      time.Time `datastore:"last_payment_date"`
	NextBillingDate      time.Time `datastore:"next_billing_date"`
	IsAdmin              bool      `datastore:"is_admin"`
	FreeMonthsRemaining  int       `datastore:"free_months_remaining"`
	MaxArticlesOnFeedAdd int       `datastore:"max_articles_on_feed_add"`
	DeletionRequestedAt  time.Time `datastore:"deletion_requested_at"`
}

type UserFeedEntity struct {
	UserID int64 `datastore:"user_id"`
	FeedID int64 `datastore:"feed_id"`
}

type UserArticleEntity struct {
	UserID    int64 `datastore:"user_id"`
	ArticleID int64 `datastore:"article_id"`
	IsRead    bool  `datastore:"is_read"`
	IsStarred bool  `datastore:"is_starred"`
}

// Load implements datastore.PropertyLoadSaver. It skips feed_id and
// published_at, which a later release adds to UserArticle: without this, a
// rollback to this version would fail with ErrFieldMismatch on every record
// the later release wrote. Any other mismatch is still an error.
func (e *UserArticleEntity) Load(props []datastore.Property) error {
	known := make([]datastore.Property, 0, len(props))
	for _, p := range props {
		if p.Name == "feed_id" || p.Name == "published_at" {
			continue
		}
		known = append(known, p)
	}
	return datastore.LoadStruct(e, known)
}

// Save implements datastore.PropertyLoadSaver.
func (e *UserArticleEntity) Save() ([]datastore.Property, error) {
	return datastore.SaveStruct(e)
}

type AdminTokenEntity struct {
	ID          int64     `datastore:"-"`
	TokenHash   string    `datastore:"token_hash"`
	Description string    `datastore:"description"`
	CreatedAt   time.Time `datastore:"created_at"`
	LastUsedAt  time.Time `datastore:"last_used_at"`
	IsActive    bool      `datastore:"is_active"`
}

type SessionEntity struct {
	ID        string    `datastore:"-"` // SessionID is the key
	UserID    int64     `datastore:"user_id"`
	CreatedAt time.Time `datastore:"created_at"`
	ExpiresAt time.Time `datastore:"expires_at"`
}

type AuditLogEntity struct {
	ID               int64     `datastore:"-"`
	Timestamp        time.Time `datastore:"timestamp"`
	AdminUserID      int64     `datastore:"admin_user_id"`
	AdminEmail       string    `datastore:"admin_email"`
	OperationType    string    `datastore:"operation_type"`
	TargetUserID     int64     `datastore:"target_user_id"`
	TargetUserEmail  string    `datastore:"target_user_email"`
	OperationDetails string    `datastore:"operation_details,noindex"`
	IPAddress        string    `datastore:"ip_address"`
	Result           string    `datastore:"result"`
	ErrorMessage     string    `datastore:"error_message,noindex"`
}

type FeedEntity struct {
	ID                    int64     `datastore:"-"`
	Title                 string    `datastore:"title"`
	URL                   string    `datastore:"url"`
	Description           string    `datastore:"description"`
	CreatedAt             time.Time `datastore:"created_at"`
	UpdatedAt             time.Time `datastore:"updated_at"`
	LastFetch             time.Time `datastore:"last_fetch"`
	LastChecked           time.Time `datastore:"last_checked"`
	LastHadNewContent     time.Time `datastore:"last_had_new_content"`
	AverageUpdateInterval int       `datastore:"average_update_interval"`
	ETag                  string    `datastore:"etag"`
	LastModified          string    `datastore:"last_modified"`
}

type ArticleEntity struct {
	ID          int64     `datastore:"-"`
	FeedID      int64     `datastore:"feed_id"`
	Title       string    `datastore:"title"`
	URL         string    `datastore:"url"`
	Content     string    `datastore:"content,noindex"`
	Description string    `datastore:"description,noindex"`
	Author      string    `datastore:"author"`
	PublishedAt time.Time `datastore:"published_at"`
	CreatedAt   time.Time `datastore:"created_at"`
	IsRead      bool      `datastore:"is_read"`
	IsStarred   bool      `datastore:"is_starred"`
}

func NewDatastoreDB(projectID string) (*DatastoreDB, error) {
	// Use context.Background() here (not a timeout context) because gRPC dials
	// lazily and stores the dial context internally. A cancelled dial context
	// causes OAuth2 token refresh failures ("context canceled") on first use
	// after the access token expires.
	client, err := datastore.NewClient(context.Background(), projectID)
	if err != nil {
		return nil, fmt.Errorf("failed to create datastore client: %w", err)
	}

	return &DatastoreDB{
		client:    client,
		projectID: projectID,
		userFeeds: newUserFeedsCache(),
		titles:    newTitleCache(),
	}, nil
}

// GetClient returns the underlying datastore client for direct access
func (db *DatastoreDB) GetClient() *datastore.Client {
	return db.client
}

func (db *DatastoreDB) Close() error {
	return db.client.Close()
}

func (db *DatastoreDB) AddFeed(feed *Feed) error {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	entity := &FeedEntity{
		Title:                 feed.Title,
		URL:                   feed.URL,
		Description:           feed.Description,
		CreatedAt:             feed.CreatedAt,
		UpdatedAt:             feed.UpdatedAt,
		LastFetch:             feed.LastFetch,
		LastChecked:           feed.LastChecked,
		LastHadNewContent:     feed.LastHadNewContent,
		AverageUpdateInterval: feed.AverageUpdateInterval,
		ETag:                  feed.ETag,
		LastModified:          feed.LastModified,
	}

	key := datastore.IncompleteKey("Feed", nil)
	key, err := db.client.Put(ctx, key, entity)
	if err != nil {
		return fmt.Errorf("failed to save feed: %w", err)
	}

	feed.ID = int(key.ID)
	return nil
}

func (db *DatastoreDB) UpdateFeed(feed *Feed) error {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	// Get the existing entity to preserve fields we're not updating
	key := datastore.IDKey("Feed", int64(feed.ID), nil)
	var existing FeedEntity
	err := db.client.Get(ctx, key, &existing)
	if err != nil {
		return fmt.Errorf("failed to get existing feed: %w", err)
	}

	// Update the fields we want to change
	existing.Title = feed.Title
	existing.Description = feed.Description
	existing.UpdatedAt = time.Now()

	// Save the updated entity
	_, err = db.client.Put(ctx, key, &existing)
	if err != nil {
		return fmt.Errorf("failed to update feed: %w", err)
	}

	return nil
}

func (db *DatastoreDB) UpdateFeedTracking(feedID int, lastChecked, lastHadNewContent time.Time, averageUpdateInterval int) error {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	key := datastore.IDKey("Feed", int64(feedID), nil)
	var entity FeedEntity
	if err := db.client.Get(ctx, key, &entity); err != nil {
		return fmt.Errorf("failed to get feed: %w", err)
	}

	entity.LastChecked = lastChecked
	// Only update LastHadNewContent if it's not zero (meaning there was new content)
	if !lastHadNewContent.IsZero() {
		entity.LastHadNewContent = lastHadNewContent
	}
	entity.AverageUpdateInterval = averageUpdateInterval

	if _, err := db.client.Put(ctx, key, &entity); err != nil {
		return fmt.Errorf("failed to update feed tracking: %w", err)
	}

	return nil
}

func (db *DatastoreDB) UpdateFeedCacheHeaders(feedID int, etag, lastModified string) error {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	key := datastore.IDKey("Feed", int64(feedID), nil)
	var entity FeedEntity
	if err := db.client.Get(ctx, key, &entity); err != nil {
		return fmt.Errorf("failed to get feed: %w", err)
	}

	entity.ETag = etag
	entity.LastModified = lastModified

	if _, err := db.client.Put(ctx, key, &entity); err != nil {
		return fmt.Errorf("failed to update feed cache headers: %w", err)
	}

	return nil
}

func (db *DatastoreDB) GetFeeds() ([]Feed, error) {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	query := datastore.NewQuery("Feed").Order("title")
	var entities []FeedEntity
	keys, err := db.client.GetAll(ctx, query, &entities)
	if err != nil {
		return nil, fmt.Errorf("failed to get feeds: %w", err)
	}

	feeds := make([]Feed, len(entities))
	for i, entity := range entities {
		entity.ID = keys[i].ID
		feeds[i] = Feed{
			ID:                    int(entity.ID),
			Title:                 entity.Title,
			URL:                   entity.URL,
			Description:           entity.Description,
			CreatedAt:             entity.CreatedAt,
			UpdatedAt:             entity.UpdatedAt,
			LastFetch:             entity.LastFetch,
			LastChecked:           entity.LastChecked,
			LastHadNewContent:     entity.LastHadNewContent,
			AverageUpdateInterval: entity.AverageUpdateInterval,
			ETag:                  entity.ETag,
			LastModified:          entity.LastModified,
		}
	}

	return feeds, nil
}

func (db *DatastoreDB) GetFeedByURL(url string) (*Feed, error) {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	query := datastore.NewQuery("Feed").FilterField("url", "=", url).Limit(1)
	var entities []FeedEntity
	keys, err := db.client.GetAll(ctx, query, &entities)
	if err != nil {
		return nil, fmt.Errorf("failed to get feed by URL: %w", err)
	}

	if len(entities) == 0 {
		return nil, nil // Feed not found
	}

	entity := entities[0]
	entity.ID = keys[0].ID
	feed := &Feed{
		ID:                    int(entity.ID),
		Title:                 entity.Title,
		URL:                   entity.URL,
		Description:           entity.Description,
		CreatedAt:             entity.CreatedAt,
		UpdatedAt:             entity.UpdatedAt,
		LastFetch:             entity.LastFetch,
		LastChecked:           entity.LastChecked,
		LastHadNewContent:     entity.LastHadNewContent,
		AverageUpdateInterval: entity.AverageUpdateInterval,
		ETag:                  entity.ETag,
		LastModified:          entity.LastModified,
	}

	return feed, nil
}

func (db *DatastoreDB) GetFeedByID(feedID int) (*Feed, error) {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	key := datastore.IDKey("Feed", int64(feedID), nil)
	var entity FeedEntity
	err := db.client.Get(ctx, key, &entity)
	if err != nil {
		if err == datastore.ErrNoSuchEntity {
			return nil, nil // Feed not found
		}
		return nil, fmt.Errorf("failed to get feed %d: %w", feedID, err)
	}

	entity.ID = key.ID
	feed := &Feed{
		ID:                    int(entity.ID),
		Title:                 entity.Title,
		URL:                   entity.URL,
		Description:           entity.Description,
		CreatedAt:             entity.CreatedAt,
		UpdatedAt:             entity.UpdatedAt,
		LastFetch:             entity.LastFetch,
		LastChecked:           entity.LastChecked,
		LastHadNewContent:     entity.LastHadNewContent,
		AverageUpdateInterval: entity.AverageUpdateInterval,
		ETag:                  entity.ETag,
		LastModified:          entity.LastModified,
	}

	return feed, nil
}

func (db *DatastoreDB) DeleteFeed(id int) error {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	feedKey := datastore.IDKey("Feed", int64(id), nil)
	if err := db.client.Delete(ctx, feedKey); err != nil {
		return fmt.Errorf("failed to delete feed: %w", err)
	}

	query := datastore.NewQuery("Article").FilterField("feed_id", "=", int64(id)).KeysOnly()
	keys, err := db.client.GetAll(ctx, query, nil)
	if err != nil {
		return fmt.Errorf("failed to get articles to delete: %w", err)
	}

	if len(keys) > 0 {
		if err := db.client.DeleteMulti(ctx, keys); err != nil {
			return fmt.Errorf("failed to delete articles: %w", err)
		}
	}

	return nil
}

func (db *DatastoreDB) AddArticle(article *Article) error {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	// Check if article already exists using keys-only query (1/3 cost of full entity read)
	query := datastore.NewQuery("Article").FilterField("url", "=", article.URL).KeysOnly().Limit(1)
	keys, err := db.client.GetAll(ctx, query, nil)
	if err != nil {
		return fmt.Errorf("failed to check for existing article: %w", err)
	}

	if len(keys) > 0 {
		// Article already exists, set the ID and return
		article.ID = int(keys[0].ID)
		return nil
	}

	entity := &ArticleEntity{
		FeedID:      int64(article.FeedID),
		Title:       article.Title,
		URL:         article.URL,
		Content:     article.Content,
		Description: article.Description,
		Author:      article.Author,
		PublishedAt: article.PublishedAt,
		CreatedAt:   article.CreatedAt,
		IsRead:      article.IsRead,
		IsStarred:   article.IsStarred,
	}

	key := datastore.IncompleteKey("Article", nil)
	key, err = db.client.Put(ctx, key, entity)
	if err != nil {
		return fmt.Errorf("failed to save article: %w", err)
	}

	article.ID = int(key.ID)
	return nil
}

func (db *DatastoreDB) GetArticles(feedID int) ([]Article, error) {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	query := datastore.NewQuery("Article").FilterField("feed_id", "=", int64(feedID)).Order("-published_at")
	var entities []ArticleEntity
	keys, err := db.client.GetAll(ctx, query, &entities)
	if err != nil {
		return nil, fmt.Errorf("failed to get articles: %w", err)
	}

	articles := make([]Article, len(entities))
	for i, entity := range entities {
		entity.ID = keys[i].ID
		articles[i] = Article{
			ID:          int(entity.ID),
			FeedID:      int(entity.FeedID),
			Title:       entity.Title,
			URL:         entity.URL,
			Content:     entity.Content,
			Description: entity.Description,
			Author:      entity.Author,
			PublishedAt: entity.PublishedAt,
			CreatedAt:   entity.CreatedAt,
			IsRead:      entity.IsRead,
			IsStarred:   entity.IsStarred,
		}
	}

	return articles, nil
}

// Legacy methods removed - use multi-user methods instead

func (db *DatastoreDB) UpdateFeedLastFetch(feedID int, lastFetch time.Time) error {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	key := datastore.IDKey("Feed", int64(feedID), nil)
	var entity FeedEntity
	if err := db.client.Get(ctx, key, &entity); err != nil {
		return fmt.Errorf("failed to get feed: %w", err)
	}

	entity.LastFetch = lastFetch
	if _, err := db.client.Put(ctx, key, &entity); err != nil {
		return fmt.Errorf("failed to update feed: %w", err)
	}

	return nil
}

// articleURLProjection is used for projection queries that retrieve only the url field.
type articleURLProjection struct {
	URL string `datastore:"url"`
}

// articleURLDeduplicationWindow is how far back we check for duplicate article URLs.
// Feed articles never reuse URLs older than this, so there's no need to scan the
// full article history. This dramatically reduces Firestore read costs.
const articleURLDeduplicationWindow = 90 * 24 * time.Hour

// FilterExistingArticleURLs returns a map of which URLs in the given slice already exist
// for the specified feed. Uses a single projection query per feed instead of one query
// per article, reducing Firestore reads from N to 1 per feed refresh cycle.
// Only checks articles created within the last 90 days to bound read costs.
func (db *DatastoreDB) FilterExistingArticleURLs(feedID int, urls []string) (map[string]bool, error) {
	defer logSlowQuery("FilterExistingArticleURLs", time.Now())
	if len(urls) == 0 {
		return map[string]bool{}, nil
	}
	ctx, cancel := newDatastoreContext()
	defer cancel()

	// Build a set of incoming URLs for fast membership testing.
	urlSet := make(map[string]struct{}, len(urls))
	for _, u := range urls {
		urlSet[u] = struct{}{}
	}

	// One projection query returns recent stored URLs for this feed.
	// The 90-day cutoff prevents scanning the full article history on every
	// cron run — the primary driver of Firestore read costs.
	cutoff := time.Now().Add(-articleURLDeduplicationWindow)
	query := datastore.NewQuery("Article").
		FilterField("feed_id", "=", int64(feedID)).
		FilterField("created_at", ">=", cutoff).
		Project("url")
	var projections []articleURLProjection
	if _, err := db.client.GetAll(ctx, query, &projections); err != nil {
		return nil, fmt.Errorf("failed to check existing article URLs: %w", err)
	}

	existing := make(map[string]bool)
	for _, p := range projections {
		if _, ok := urlSet[p.URL]; ok {
			existing[p.URL] = true
		}
	}
	return existing, nil
}

// UpdateFeedAfterRefresh writes all post-refresh tracking fields in a single Get+Put,
// replacing the three separate UpdateFeedTracking / UpdateFeedLastFetch /
// UpdateFeedCacheHeaders calls that previously ran on every successful feed refresh.
func (db *DatastoreDB) UpdateFeedAfterRefresh(feedID int, lastChecked, lastHadNewContent time.Time, averageUpdateInterval int, lastFetch time.Time, etag, lastModified string) error {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	key := datastore.IDKey("Feed", int64(feedID), nil)
	var entity FeedEntity
	if err := db.client.Get(ctx, key, &entity); err != nil {
		return fmt.Errorf("failed to get feed: %w", err)
	}

	entity.LastChecked = lastChecked
	if !lastHadNewContent.IsZero() {
		entity.LastHadNewContent = lastHadNewContent
	}
	entity.AverageUpdateInterval = averageUpdateInterval
	entity.LastFetch = lastFetch
	entity.ETag = etag
	entity.LastModified = lastModified

	if _, err := db.client.Put(ctx, key, &entity); err != nil {
		return fmt.Errorf("failed to update feed after refresh: %w", err)
	}

	return nil
}

// User methods for Datastore
func (db *DatastoreDB) CreateUser(user *User) error {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	// Set default subscription values for new users
	if user.SubscriptionStatus == "" {
		user.SubscriptionStatus = "trial"
	}
	if user.TrialEndsAt.IsZero() {
		user.TrialEndsAt = user.CreatedAt.AddDate(0, 0, 30) // 30 days from creation
	}
	if user.MaxArticlesOnFeedAdd == 0 {
		user.MaxArticlesOnFeedAdd = 100 // Default to 100 articles
	}

	entity := &UserEntity{
		GoogleID:             user.GoogleID,
		Email:                user.Email,
		Name:                 user.Name,
		Avatar:               user.Avatar,
		CreatedAt:            user.CreatedAt,
		SubscriptionStatus:   user.SubscriptionStatus,
		SubscriptionID:       user.SubscriptionID,
		TrialEndsAt:          user.TrialEndsAt,
		LastPaymentDate:      user.LastPaymentDate,
		NextBillingDate:      user.NextBillingDate,
		IsAdmin:              user.IsAdmin,
		FreeMonthsRemaining:  user.FreeMonthsRemaining,
		MaxArticlesOnFeedAdd: user.MaxArticlesOnFeedAdd,
		DeletionRequestedAt:  user.DeletionRequestedAt,
	}

	// Allocate the ID outside the transaction, so a retried transaction
	// writes the same key.
	keys, err := db.client.AllocateIDs(ctx, []*datastore.Key{datastore.IncompleteKey("User", nil)})
	if err != nil {
		return fmt.Errorf("failed to allocate user ID: %w", err)
	}
	key := keys[0]

	// Datastore has no unique constraint, so the GoogleIDIndex entity, keyed by
	// the Google ID, stands in for one. Of two concurrent first sign-ins, the
	// transaction that commits second is aborted and retried, and its retry
	// finds the index entity.
	indexKey := googleIDIndexKey(user.GoogleID)
	_, err = db.client.RunInTransaction(ctx, func(tx *datastore.Transaction) error {
		var existing GoogleIDIndexEntity
		err := tx.Get(indexKey, &existing)
		if err == nil {
			return ErrGoogleIDTaken
		}
		if err != datastore.ErrNoSuchEntity {
			return fmt.Errorf("failed to check Google ID: %w", err)
		}
		_, err = tx.PutMulti(
			[]*datastore.Key{indexKey, key},
			[]interface{}{&GoogleIDIndexEntity{UserID: key.ID}, entity},
		)
		return err
	})
	if errors.Is(err, ErrGoogleIDTaken) {
		return ErrGoogleIDTaken
	}
	if err != nil {
		return fmt.Errorf("failed to save user: %w", err)
	}

	user.ID = int(key.ID)
	return nil
}

// GoogleIDIndexEntity records which user owns a Google ID. Its key name is
// the Google ID. CreateUser writes it and DeleteUserAccount removes it.
// Accounts created before it existed have none, which is safe: sign-in finds
// them by their google_id property and never calls CreateUser for them.
type GoogleIDIndexEntity struct {
	UserID int64 `datastore:"user_id,noindex"`
}

func googleIDIndexKey(googleID string) *datastore.Key {
	return datastore.NameKey("GoogleIDIndex", googleID, nil)
}

func (db *DatastoreDB) GetUserByGoogleID(googleID string) (*User, error) {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	query := datastore.NewQuery("User").FilterField("google_id", "=", googleID).Limit(1)
	var entities []UserEntity
	keys, err := db.client.GetAll(ctx, query, &entities)
	if err != nil {
		return nil, fmt.Errorf("failed to query user: %w", err)
	}

	if len(entities) == 0 {
		return nil, ErrUserNotFound
	}

	entity := entities[0]
	entity.ID = keys[0].ID

	maxArticles := entity.MaxArticlesOnFeedAdd
	if maxArticles == 0 {
		maxArticles = 100 // Default for existing users
	}

	return &User{
		ID:                   int(entity.ID),
		GoogleID:             entity.GoogleID,
		Email:                entity.Email,
		Name:                 entity.Name,
		Avatar:               entity.Avatar,
		CreatedAt:            entity.CreatedAt,
		SubscriptionStatus:   entity.SubscriptionStatus,
		SubscriptionID:       entity.SubscriptionID,
		TrialEndsAt:          entity.TrialEndsAt,
		LastPaymentDate:      entity.LastPaymentDate,
		NextBillingDate:      entity.NextBillingDate,
		IsAdmin:              entity.IsAdmin,
		FreeMonthsRemaining:  entity.FreeMonthsRemaining,
		MaxArticlesOnFeedAdd: maxArticles,
		DeletionRequestedAt:  entity.DeletionRequestedAt,
	}, nil
}

func (db *DatastoreDB) GetUserByID(userID int) (*User, error) {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	key := datastore.IDKey("User", int64(userID), nil)
	var entity UserEntity
	if err := db.client.Get(ctx, key, &entity); err != nil {
		if err == datastore.ErrNoSuchEntity {
			return nil, fmt.Errorf("failed to get user: %w: %w", ErrUserNotFound, err)
		}
		return nil, fmt.Errorf("failed to get user: %w", err)
	}

	entity.ID = int64(userID)

	maxArticles := entity.MaxArticlesOnFeedAdd
	if maxArticles == 0 {
		maxArticles = 100 // Default for existing users
	}

	return &User{
		ID:                   int(entity.ID),
		GoogleID:             entity.GoogleID,
		Email:                entity.Email,
		Name:                 entity.Name,
		Avatar:               entity.Avatar,
		CreatedAt:            entity.CreatedAt,
		SubscriptionStatus:   entity.SubscriptionStatus,
		SubscriptionID:       entity.SubscriptionID,
		TrialEndsAt:          entity.TrialEndsAt,
		LastPaymentDate:      entity.LastPaymentDate,
		NextBillingDate:      entity.NextBillingDate,
		IsAdmin:              entity.IsAdmin,
		FreeMonthsRemaining:  entity.FreeMonthsRemaining,
		MaxArticlesOnFeedAdd: maxArticles,
		DeletionRequestedAt:  entity.DeletionRequestedAt,
	}, nil
}

// GetUserFeeds returns userID's subscribed feeds, serving from an in-memory
// cache when available. The cache is invalidated on subscribe/unsubscribe, so
// a hit here is still current except for drift between App Engine instances
// within the cache's TTL.
func (db *DatastoreDB) GetUserFeeds(userID int) ([]Feed, error) {
	if feeds, ok := db.userFeeds.get(userID); ok {
		return feeds, nil
	}

	feeds, err := db.fetchUserFeeds(userID)
	if err != nil {
		return nil, err
	}

	db.userFeeds.set(userID, feeds)
	return feeds, nil
}

// fetchUserFeeds reads userID's subscribed feeds directly from Datastore,
// bypassing the cache.
func (db *DatastoreDB) fetchUserFeeds(userID int) ([]Feed, error) {
	defer logSlowQuery("GetUserFeeds", time.Now())
	ctx, cancel := newDatastoreContext()
	defer cancel()

	// Use eventually consistent query, but with retry logic for recent changes
	query := datastore.NewQuery("UserFeed").FilterField("user_id", "=", int64(userID))
	var userFeedEntities []UserFeedEntity
	_, err := db.client.GetAll(ctx, query, &userFeedEntities)
	if err != nil {
		return nil, fmt.Errorf("failed to get user feeds: %w", err)
	}

	if len(userFeedEntities) == 0 {
		return []Feed{}, nil
	}

	// Get feed IDs
	feedIDs := make([]int64, len(userFeedEntities))
	for i, uf := range userFeedEntities {
		feedIDs[i] = uf.FeedID
	}

	// Query for the actual feeds
	feedKeys := make([]*datastore.Key, len(feedIDs))
	for i, feedID := range feedIDs {
		feedKeys[i] = datastore.IDKey("Feed", feedID, nil)
	}

	feedEntities := make([]FeedEntity, len(feedKeys))
	err = db.client.GetMulti(ctx, feedKeys, feedEntities)
	if err != nil {
		// Check for partial success - some feeds might exist, others might not
		if multiErr, ok := err.(datastore.MultiError); ok {
			validFeeds := []Feed{}
			for i, singleErr := range multiErr {
				if singleErr == nil {
					entity := feedEntities[i]
					entity.ID = feedIDs[i]
					validFeeds = append(validFeeds, Feed{
						ID:                    int(entity.ID),
						Title:                 entity.Title,
						URL:                   entity.URL,
						Description:           entity.Description,
						CreatedAt:             entity.CreatedAt,
						UpdatedAt:             entity.UpdatedAt,
						LastFetch:             entity.LastFetch,
						LastChecked:           entity.LastChecked,
						LastHadNewContent:     entity.LastHadNewContent,
						AverageUpdateInterval: entity.AverageUpdateInterval,
						ETag:                  entity.ETag,
						LastModified:          entity.LastModified,
					})
				}
			}
			return validFeeds, nil
		}
		return nil, fmt.Errorf("failed to get feeds: %w", err)
	}

	feeds := make([]Feed, len(feedEntities))
	for i, entity := range feedEntities {
		entity.ID = feedIDs[i]
		feeds[i] = Feed{
			ID:                    int(entity.ID),
			Title:                 entity.Title,
			URL:                   entity.URL,
			Description:           entity.Description,
			CreatedAt:             entity.CreatedAt,
			UpdatedAt:             entity.UpdatedAt,
			LastFetch:             entity.LastFetch,
			LastChecked:           entity.LastChecked,
			LastHadNewContent:     entity.LastHadNewContent,
			AverageUpdateInterval: entity.AverageUpdateInterval,
			ETag:                  entity.ETag,
			LastModified:          entity.LastModified,
		}
	}

	return feeds, nil
}

func (db *DatastoreDB) SubscribeUserToFeed(userID, feedID int) error {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	// Check if subscription already exists using keys-only query (1/3 cost of full entity read)
	query := datastore.NewQuery("UserFeed").
		FilterField("user_id", "=", int64(userID)).
		FilterField("feed_id", "=", int64(feedID)).
		KeysOnly().
		Limit(1)

	keys, err := db.client.GetAll(ctx, query, nil)
	if err != nil {
		return fmt.Errorf("failed to check existing subscription: %w", err)
	}

	if len(keys) > 0 {
		// Already subscribed
		return nil
	}

	// Create new subscription
	entity := &UserFeedEntity{
		UserID: int64(userID),
		FeedID: int64(feedID),
	}

	// Use a composite key to ensure uniqueness
	key := datastore.NameKey("UserFeed", fmt.Sprintf("%d_%d", userID, feedID), nil)
	_, err = db.client.Put(ctx, key, entity)
	if err != nil {
		return fmt.Errorf("failed to create subscription: %w", err)
	}

	db.userFeeds.invalidate(userID)
	return nil
}

func (db *DatastoreDB) UnsubscribeUserFromFeed(userID, feedID int) error {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	// Remove the user-feed subscription
	// Note: Orphaned UserArticle entities will be cleaned up by periodic background job
	// (see CleanupOrphanedUserArticles)
	key := datastore.NameKey("UserFeed", fmt.Sprintf("%d_%d", userID, feedID), nil)
	err := db.client.Delete(ctx, key)
	if err != nil {
		return fmt.Errorf("failed to delete subscription: %w", err)
	}

	db.userFeeds.invalidate(userID)
	return nil
}

func (db *DatastoreDB) GetUserArticles(userID int) ([]Article, error) {
	result, err := db.GetUserArticlesPaginated(userID, 50, "", false) // Default: first 50 articles
	if err != nil {
		return nil, err
	}
	return result.Articles, nil
}

// articleRef is a lightweight projection result used for global sorting before fetching full entities.
type articleRef struct {
	key         *datastore.Key
	feedID      int64
	publishedAt time.Time
}

// articlePublishedAtProjection holds only the published_at field for projection queries.
// Using a projection query on indexed fields is a Datastore "small operation" (~1/6 the cost
// of a full entity read), so we use this to sort across feeds before fetching full articles.
type articlePublishedAtProjection struct {
	PublishedAt time.Time `datastore:"published_at"`
}

// scanPosition is where a pagination scan resumes. With inclusive set it is
// the cursor article: older articles, plus articles at the same time with a
// lower ID. Without it, only articles strictly older than `at`. A zero `at`
// starts from the newest article.
type scanPosition struct {
	at        time.Time
	id        int64
	inclusive bool
}

func (p scanPosition) admits(ref articleRef) bool {
	if p.at.IsZero() || ref.publishedAt.Before(p.at) {
		return true
	}
	return p.inclusive && ref.publishedAt.Equal(p.at) && ref.key.ID < p.id
}

// feedWindow summarises one feed's projection in a pagination round.
type feedWindow struct {
	full   bool      // the query returned a full window, so older articles may exist
	oldest time.Time // publish time of the oldest ref returned
}

// sortArticleRefs orders refs newest first, breaking ties by key ID
// descending, the order the pagination cursor encodes.
func sortArticleRefs(refs []articleRef) {
	sort.Slice(refs, func(i, j int) bool {
		if refs[i].publishedAt.Equal(refs[j].publishedAt) {
			return refs[i].key.ID > refs[j].key.ID
		}
		return refs[i].publishedAt.After(refs[j].publishedAt)
	})
}

// projectArticleRefs projects up to window refs per feed, newest first, from
// the articles at or below pos. Feeds with no refs are absent from windows.
func (db *DatastoreDB) projectArticleRefs(ctx context.Context, feedIDs []int64, pos scanPosition, window int) ([]articleRef, map[int64]feedWindow, error) {
	type feedResult struct {
		fid  int64
		refs []articleRef
	}

	results := make([]feedResult, len(feedIDs))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(maxConcurrentFeedProjections)

	for i, fid := range feedIDs {
		i, fid := i, fid
		g.Go(func() error {
			query := datastore.NewQuery("Article").FilterField("feed_id", "=", fid)
			if !pos.at.IsZero() {
				op := "<"
				if pos.inclusive {
					op = "<="
				}
				query = query.FilterField("published_at", op, pos.at)
			}
			query = query.Order("-published_at").Limit(window).Project("published_at")

			var projs []articlePublishedAtProjection
			keys, err := db.client.GetAll(gctx, query, &projs)
			if err != nil {
				return fmt.Errorf("failed to project articles for feed %d: %w", fid, err)
			}
			feedRefs := make([]articleRef, len(projs))
			for j := range projs {
				feedRefs[j] = articleRef{key: keys[j], feedID: fid, publishedAt: projs[j].PublishedAt}
			}
			results[i] = feedResult{fid: fid, refs: feedRefs}
			return nil
		})
	}

	if err := g.Wait(); err != nil {
		return nil, nil, err
	}

	var refs []articleRef
	windows := make(map[int64]feedWindow)
	for _, r := range results {
		if len(r.refs) == 0 {
			continue
		}
		refs = append(refs, r.refs...)
		windows[r.fid] = feedWindow{
			full:   len(r.refs) == window,
			oldest: r.refs[len(r.refs)-1].publishedAt,
		}
	}
	return refs, windows, nil
}

// articleRefsAt returns the articles in the given feeds published exactly at
// t, up to maxTiedArticleRefs per feed. Feed content is external, so a feed
// can give any number of articles one timestamp; past the cap, some of those
// articles are skipped rather than read on every page request.
func (db *DatastoreDB) articleRefsAt(ctx context.Context, feedIDs []int64, t time.Time) ([]articleRef, error) {
	var refs []articleRef
	for _, fid := range feedIDs {
		query := datastore.NewQuery("Article").
			FilterField("feed_id", "=", fid).
			FilterField("published_at", "=", t).
			Limit(maxTiedArticleRefs).
			KeysOnly()
		keys, err := db.client.GetAll(ctx, query, nil)
		if err != nil {
			return nil, fmt.Errorf("failed to fetch articles at frontier for feed %d: %w", fid, err)
		}
		for _, key := range keys {
			refs = append(refs, articleRef{key: key, feedID: fid, publishedAt: t})
		}
	}
	return refs, nil
}

// loadUserArticleStatuses adds the user's read and star status for refs to
// statusMap. Missing records mean unread and unstarred; on failure the refs
// are left out, which reads the same way.
func (db *DatastoreDB) loadUserArticleStatuses(ctx context.Context, userID int, refs []articleRef, statusMap map[int64]UserArticleEntity) {
	if len(refs) == 0 {
		return
	}
	keys := make([]*datastore.Key, len(refs))
	for i, ref := range refs {
		keys[i] = datastore.NameKey("UserArticle", fmt.Sprintf("%d_%d", userID, ref.key.ID), nil)
	}
	userArticles := make([]UserArticleEntity, len(keys))
	err := db.client.GetMulti(ctx, keys, userArticles)
	if multiErr, ok := err.(datastore.MultiError); ok {
		for i, singleErr := range multiErr {
			if singleErr == nil {
				statusMap[userArticles[i].ArticleID] = userArticles[i]
			}
		}
	} else if err == nil {
		for _, ua := range userArticles {
			statusMap[ua.ArticleID] = ua
		}
	}
}

func (db *DatastoreDB) GetUserArticlesPaginated(userID int, limit int, cursor string, unreadOnly bool) (*ArticlePaginationResult, error) {
	return db.getUserArticlesPaginated(userID, 0, limit, cursor, unreadOnly)
}

// GetUserFeedArticlesPaginated fetches a single feed's articles with the same cursor-based
// pagination as GetUserArticlesPaginated. Returns an empty result if the user isn't
// subscribed to feedID.
func (db *DatastoreDB) GetUserFeedArticlesPaginated(userID, feedID int, limit int, cursor string, unreadOnly bool) (*ArticlePaginationResult, error) {
	return db.getUserArticlesPaginated(userID, feedID, limit, cursor, unreadOnly)
}

// getUserArticlesPaginated backs both GetUserArticlesPaginated and GetUserFeedArticlesPaginated.
// feedID of 0 means "all of the user's feeds"; a nonzero feedID restricts to that one feed.
func (db *DatastoreDB) getUserArticlesPaginated(userID, feedID int, limit int, cursor string, unreadOnly bool) (*ArticlePaginationResult, error) {
	defer logSlowQuery("GetUserArticlesPaginated", time.Now())
	ctx, cancel := newDatastoreContext()
	defer cancel()

	feeds, err := db.GetUserFeeds(userID)
	if err != nil {
		return nil, fmt.Errorf("failed to get user feeds: %w", err)
	}
	if feedID != 0 {
		var only *Feed
		for i := range feeds {
			if feeds[i].ID == feedID {
				only = &feeds[i]
				break
			}
		}
		if only == nil {
			// User is not subscribed to this feed.
			return &ArticlePaginationResult{Articles: []Article{}, NextCursor: ""}, nil
		}
		feeds = []Feed{*only}
	}
	if len(feeds) == 0 {
		return &ArticlePaginationResult{Articles: []Article{}, NextCursor: ""}, nil
	}

	feedTitleMap := make(map[int]string)
	feedIDs := make([]int64, len(feeds))
	for i, feed := range feeds {
		feedIDs[i] = int64(feed.ID)
		feedTitleMap[feed.ID] = feed.Title
	}

	pos := scanPosition{}
	if cursor != "" {
		cursorData, err := decodeSQLiteCursor(cursor)
		if err != nil {
			return nil, fmt.Errorf("invalid cursor: %w", err)
		}
		pos = scanPosition{at: cursorData.PublishedAt, id: int64(cursorData.ID), inclusive: true}
	}

	// One more ref per feed than the page needs, so the feed that sets the
	// frontier (below) always contributes a full page.
	window := limit + 1
	if window > maxArticlesPerFeed {
		window = maxArticlesPerFeed
	}

	// The scan runs in rounds. Each round projects the next window of refs
	// per feed below the scan position. A feed that fills its window may have
	// more articles older than its oldest ref, so refs are only trusted down
	// to the frontier: the newest of those oldest times. Articles exactly at
	// the frontier may continue past a window (feeds with day-only or missing
	// dates share timestamps), so those are fetched in full. A round that
	// leaves the page short, which happens when unreadOnly skips read
	// articles, continues strictly below the frontier.
	page := make([]articleRef, 0, limit)
	statusMap := make(map[int64]UserArticleEntity)
	activeFeeds := feedIDs
	scanned := 0
	var nextCursor string
	for round := 0; ; round++ {
		refs, windows, err := db.projectArticleRefs(ctx, activeFeeds, pos, window)
		if err != nil {
			return nil, err
		}

		var frontier time.Time
		for _, w := range windows {
			if w.full && w.oldest.After(frontier) {
				frontier = w.oldest
			}
		}
		if !frontier.IsZero() {
			var tieFeeds []int64
			for fid, w := range windows {
				if w.full && w.oldest.Equal(frontier) {
					tieFeeds = append(tieFeeds, fid)
				}
			}
			ties, err := db.articleRefsAt(ctx, tieFeeds, frontier)
			if err != nil {
				return nil, err
			}
			refs = append(refs, ties...)
		}

		seen := make(map[int64]bool, len(refs))
		candidates := make([]articleRef, 0, len(refs))
		for _, ref := range refs {
			if seen[ref.key.ID] || !pos.admits(ref) {
				continue
			}
			if !frontier.IsZero() && ref.publishedAt.Before(frontier) {
				continue
			}
			seen[ref.key.ID] = true
			candidates = append(candidates, ref)
		}
		sortArticleRefs(candidates)

		i := 0
		statusLoaded := 0
		ensureStatusLoaded := func(idx int) {
			if idx < statusLoaded {
				return
			}
			upto := idx + unreadStatusChunk
			if upto > len(candidates) {
				upto = len(candidates)
			}
			db.loadUserArticleStatuses(ctx, userID, candidates[statusLoaded:upto], statusMap)
			statusLoaded = upto
		}
		for ; i < len(candidates) && len(page) < limit; i++ {
			if unreadOnly {
				ensureStatusLoaded(i)
			}
			scanned++
			if unreadOnly && statusMap[candidates[i].key.ID].IsRead {
				continue
			}
			page = append(page, candidates[i])
		}

		// A full window means that feed has articles older than this round.
		moreBelowFrontier := !frontier.IsZero()
		if len(page) == limit {
			moreInCandidates := i < len(candidates)
			if unreadOnly && moreInCandidates {
				// The remaining candidates in this round may all be read
				// (e.g. they trail the page in the same window). Peek ahead
				// to confirm at least one is actually unread, so the page
				// isn't followed by a "Load More" with nothing left to find.
				moreInCandidates = false
				for j := i; j < len(candidates); j++ {
					if scanned >= maxScannedArticleRefs {
						// Unresolved within the per-request budget; assume
						// more may exist and let the next page's scan
						// resolve it.
						moreInCandidates = true
						break
					}
					ensureStatusLoaded(j)
					scanned++
					if !statusMap[candidates[j].key.ID].IsRead {
						moreInCandidates = true
						break
					}
				}
			}
			if moreInCandidates || moreBelowFrontier {
				last := page[len(page)-1]
				nextCursor = encodeSQLiteCursor(int(last.key.ID), last.publishedAt)
			}
			break
		}
		if !moreBelowFrontier {
			break
		}
		if len(candidates) > 0 && (scanned >= maxScannedArticleRefs || round+1 >= maxPaginationRounds) {
			// Bound the work per request: return a short page whose cursor
			// resumes after the last article examined.
			last := candidates[len(candidates)-1]
			nextCursor = encodeSQLiteCursor(int(last.key.ID), last.publishedAt)
			break
		}

		// Continue below the frontier with the feeds that still have refs there.
		next := activeFeeds[:0:0]
		for fid, w := range windows {
			if w.full || w.oldest.Before(frontier) {
				next = append(next, fid)
			}
		}
		activeFeeds = next
		pos = scanPosition{at: frontier}
	}

	if len(page) == 0 {
		return &ArticlePaginationResult{Articles: []Article{}, NextCursor: nextCursor}, nil
	}
	if !unreadOnly {
		db.loadUserArticleStatuses(ctx, userID, page, statusMap)
	}
	// Fetch full article entities for only the page we're returning.
	articleKeys := make([]*datastore.Key, len(page))
	for i, ref := range page {
		articleKeys[i] = ref.key
	}
	articleEntities := make([]ArticleEntity, len(articleKeys))
	fetchErr := db.client.GetMulti(ctx, articleKeys, articleEntities)
	multiErr, isME := fetchErr.(datastore.MultiError)

	articles := make([]Article, 0, len(page))
	for i, entity := range articleEntities {
		if isME && multiErr[i] != nil {
			continue
		}
		entity.ID = page[i].key.ID
		feedID := int(entity.FeedID)
		ua := statusMap[entity.ID]
		articles = append(articles, Article{
			ID:          int(entity.ID),
			FeedID:      feedID,
			FeedTitle:   feedTitleMap[feedID],
			Title:       entity.Title,
			URL:         entity.URL,
			Description: entity.Description,
			Author:      entity.Author,
			PublishedAt: entity.PublishedAt,
			CreatedAt:   entity.CreatedAt,
			IsRead:      ua.IsRead,
			IsStarred:   ua.IsStarred,
		})
	}
	if !isME && fetchErr != nil {
		return nil, fmt.Errorf("failed to fetch article entities: %w", fetchErr)
	}

	return &ArticlePaginationResult{
		Articles:   articles,
		NextCursor: nextCursor,
	}, nil
}

func (db *DatastoreDB) GetUserFeedArticles(userID, feedID int) ([]Article, error) {
	defer logSlowQuery("GetUserFeedArticles", time.Now())
	ctx, cancel := newDatastoreContext()
	defer cancel()

	// First verify user is subscribed to this feed using keys-only query (1/3 cost)
	subscriptionQuery := datastore.NewQuery("UserFeed").
		FilterField("user_id", "=", int64(userID)).
		FilterField("feed_id", "=", int64(feedID)).
		KeysOnly().
		Limit(1)

	keys, err := db.client.GetAll(ctx, subscriptionQuery, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to check user subscription: %w", err)
	}

	if len(keys) == 0 {
		// User is not subscribed to this feed
		return []Article{}, nil
	}

	// Get the feed to retrieve its title
	feed, err := db.GetFeedByID(feedID)
	if err != nil {
		return nil, fmt.Errorf("failed to get feed: %w", err)
	}

	// Get articles for the feed
	query := datastore.NewQuery("Article").FilterField("feed_id", "=", int64(feedID)).Order("-published_at")
	var articleEntities []ArticleEntity
	articleKeys, err := db.client.GetAll(ctx, query, &articleEntities)
	if err != nil {
		return nil, fmt.Errorf("failed to get articles: %w", err)
	}

	if len(articleEntities) == 0 {
		return []Article{}, nil
	}

	// Batch lookup user article statuses for better performance
	// Process in chunks to handle feeds with >1000 articles (Datastore GetMulti limit)
	statusMap := make(map[int64]UserArticleEntity)
	chunkSize := 1000

	for i := 0; i < len(articleEntities); i += chunkSize {
		end := i + chunkSize
		if end > len(articleEntities) {
			end = len(articleEntities)
		}

		// Create keys for this chunk
		chunkKeys := articleKeys[i:end]
		userArticleKeys := make([]*datastore.Key, len(chunkKeys))
		for j, key := range chunkKeys {
			articleID := key.ID
			userArticleKeys[j] = datastore.NameKey("UserArticle", fmt.Sprintf("%d_%d", userID, articleID), nil)
		}

		// Use GetMulti for efficient batch read of this chunk
		userArticles := make([]UserArticleEntity, len(userArticleKeys))
		err = db.client.GetMulti(ctx, userArticleKeys, userArticles)

		// Process results from this chunk
		if multiErr, ok := err.(datastore.MultiError); ok {
			// Handle partial results - some UserArticle entities may not exist
			for j, singleErr := range multiErr {
				if singleErr == nil {
					articleID := chunkKeys[j].ID
					statusMap[articleID] = userArticles[j]
				}
				// Ignore ErrNoSuchEntity and other errors - they mean unread/unstarred
			}
		} else if err == nil {
			// All UserArticle entities exist in this chunk
			for j, userArticle := range userArticles {
				articleID := chunkKeys[j].ID
				statusMap[articleID] = userArticle
			}
		} else {
			// Complete failure for this chunk - this is a real error, not just missing entities
			return nil, fmt.Errorf("failed to get user article statuses: %w", err)
		}
	}

	// Build articles with user status
	articles := make([]Article, len(articleEntities))
	for i, entity := range articleEntities {
		entity.ID = articleKeys[i].ID
		articleID := articleKeys[i].ID

		// Get user status from map (defaults to false if not found)
		isRead := false
		isStarred := false
		if userStatus, exists := statusMap[articleID]; exists {
			isRead = userStatus.IsRead
			isStarred = userStatus.IsStarred
		}

		articles[i] = Article{
			ID:          int(entity.ID),
			FeedID:      int(entity.FeedID),
			FeedTitle:   feed.Title,
			Title:       entity.Title,
			URL:         entity.URL,
			Description: entity.Description,
			Author:      entity.Author,
			PublishedAt: entity.PublishedAt,
			CreatedAt:   entity.CreatedAt,
			IsRead:      isRead,
			IsStarred:   isStarred,
		}
	}

	return articles, nil
}

func (db *DatastoreDB) GetArticleByID(userID, articleID int) (*Article, error) {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	key := datastore.IDKey("Article", int64(articleID), nil)
	var entity ArticleEntity
	if err := db.client.Get(ctx, key, &entity); err != nil {
		if err == datastore.ErrNoSuchEntity {
			return nil, nil
		}
		return nil, fmt.Errorf("failed to get article: %w", err)
	}
	entity.ID = int64(articleID)

	// Verify user is subscribed to this feed
	subQuery := datastore.NewQuery("UserFeed").
		FilterField("user_id", "=", int64(userID)).
		FilterField("feed_id", "=", entity.FeedID).
		KeysOnly().
		Limit(1)
	subKeys, err := db.client.GetAll(ctx, subQuery, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to check user subscription: %w", err)
	}
	if len(subKeys) == 0 {
		return nil, nil
	}

	feed, err := db.GetFeedByID(int(entity.FeedID))
	if err != nil {
		return nil, fmt.Errorf("failed to get feed: %w", err)
	}

	uaKey := datastore.NameKey("UserArticle", fmt.Sprintf("%d_%d", userID, articleID), nil)
	var ua UserArticleEntity
	isRead, isStarred := false, false
	if err := db.client.Get(ctx, uaKey, &ua); err == nil {
		isRead = ua.IsRead
		isStarred = ua.IsStarred
	}

	return &Article{
		ID:          int(entity.ID),
		FeedID:      int(entity.FeedID),
		FeedTitle:   feed.Title,
		Title:       entity.Title,
		URL:         entity.URL,
		Content:     entity.Content,
		Description: entity.Description,
		Author:      entity.Author,
		PublishedAt: entity.PublishedAt,
		CreatedAt:   entity.CreatedAt,
		IsRead:      isRead,
		IsStarred:   isStarred,
	}, nil
}

func (db *DatastoreDB) GetUserArticleStatus(userID, articleID int) (*UserArticle, error) {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	key := datastore.NameKey("UserArticle", fmt.Sprintf("%d_%d", userID, articleID), nil)
	var entity UserArticleEntity
	err := db.client.Get(ctx, key, &entity)
	if err != nil {
		if err == datastore.ErrNoSuchEntity {
			return nil, fmt.Errorf("user article status not found")
		}
		return nil, fmt.Errorf("failed to get user article status: %w", err)
	}

	return &UserArticle{
		UserID:    int(entity.UserID),
		ArticleID: int(entity.ArticleID),
		IsRead:    entity.IsRead,
		IsStarred: entity.IsStarred,
	}, nil
}

func (db *DatastoreDB) SetUserArticleStatus(userID, articleID int, isRead, isStarred bool) error {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	entity := &UserArticleEntity{
		UserID:    int64(userID),
		ArticleID: int64(articleID),
		IsRead:    isRead,
		IsStarred: isStarred,
	}

	key := datastore.NameKey("UserArticle", fmt.Sprintf("%d_%d", userID, articleID), nil)
	_, err := db.client.Put(ctx, key, entity)
	if err != nil {
		return fmt.Errorf("failed to set user article status: %w", err)
	}

	return nil
}

// verifyUserSubscribedToArticle confirms userID is subscribed to the feed
// that articleID belongs to, so per-user article mutations can't be applied
// to articles from feeds the user never subscribed to. Article IDs are
// sequential and guessable, so this check can't be skipped just because the
// caller already knows the ID.
func (db *DatastoreDB) verifyUserSubscribedToArticle(ctx context.Context, userID, articleID int) error {
	key := datastore.IDKey("Article", int64(articleID), nil)
	var entity ArticleEntity
	if err := db.client.Get(ctx, key, &entity); err != nil {
		if err == datastore.ErrNoSuchEntity {
			return ErrArticleAccessDenied
		}
		return fmt.Errorf("failed to get article: %w", err)
	}

	subQuery := datastore.NewQuery("UserFeed").
		FilterField("user_id", "=", int64(userID)).
		FilterField("feed_id", "=", entity.FeedID).
		KeysOnly().
		Limit(1)
	subKeys, err := db.client.GetAll(ctx, subQuery, nil)
	if err != nil {
		return fmt.Errorf("failed to check user subscription: %w", err)
	}
	if len(subKeys) == 0 {
		return ErrArticleAccessDenied
	}
	return nil
}

func (db *DatastoreDB) MarkUserArticleRead(userID, articleID int, isRead bool) error {
	ctx, cancel := newDatastoreContext()
	defer cancel()
	if err := db.verifyUserSubscribedToArticle(ctx, userID, articleID); err != nil {
		return err
	}

	// Get existing status or create new one
	existing, err := db.GetUserArticleStatus(userID, articleID)
	isStarred := false
	if err == nil && existing != nil {
		isStarred = existing.IsStarred
	}

	return db.SetUserArticleStatus(userID, articleID, isRead, isStarred)
}

func (db *DatastoreDB) ToggleUserArticleStar(userID, articleID int) error {
	ctx, cancel := newDatastoreContext()
	defer cancel()
	if err := db.verifyUserSubscribedToArticle(ctx, userID, articleID); err != nil {
		return err
	}

	// Get existing status
	existing, err := db.GetUserArticleStatus(userID, articleID)
	isRead := false
	isStarred := false

	if err == nil && existing != nil {
		isRead = existing.IsRead
		isStarred = existing.IsStarred
	}

	// Toggle starred status
	return db.SetUserArticleStatus(userID, articleID, isRead, !isStarred)
}

func (db *DatastoreDB) BatchSetUserArticleStatus(userID int, articles []Article, isRead, isStarred bool) error {
	defer logSlowQuery("BatchSetUserArticleStatus", time.Now())
	if len(articles) == 0 {
		return nil
	}

	ctx, cancel := newDatastoreContext()
	defer cancel()

	// Wrap all chunk writes in a single transaction so a failure in any chunk
	// rolls back the entire operation instead of leaving a partial update committed.
	_, err := db.client.RunInTransaction(ctx, func(tx *datastore.Transaction) error {
		chunkSize := 500 // Cloud Datastore supports up to 500 entities per batch commit
		for i := 0; i < len(articles); i += chunkSize {
			end := i + chunkSize
			if end > len(articles) {
				end = len(articles)
			}

			chunk := articles[i:end]
			entities := make([]*UserArticleEntity, len(chunk))
			keys := make([]*datastore.Key, len(chunk))

			for j, article := range chunk {
				entities[j] = &UserArticleEntity{
					UserID:    int64(userID),
					ArticleID: int64(article.ID),
					IsRead:    isRead,
					IsStarred: isStarred,
				}
				keyStr := fmt.Sprintf("%d_%d", userID, article.ID)
				keys[j] = datastore.NameKey("UserArticle", keyStr, nil)
			}

			if _, err := tx.PutMulti(keys, entities); err != nil {
				return fmt.Errorf("failed to write article status batch: %w", err)
			}
		}
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to batch set article statuses: %w", err)
	}
	return nil
}

func (db *DatastoreDB) MarkAllUserArticlesRead(userID int) (int, error) {
	defer logSlowQuery("MarkAllUserArticlesRead", time.Now())
	ctx, cancel := newDatastoreContext()
	defer cancel()

	feeds, err := db.GetUserFeeds(userID)
	if err != nil {
		return 0, fmt.Errorf("failed to get user feeds: %w", err)
	}
	if len(feeds) == 0 {
		return 0, nil
	}

	// Collect all article IDs via keys-only queries (avoids loading article
	// bodies), run in parallel across feeds since each query is independent.
	idsByFeed := make([][]int64, len(feeds))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(maxConcurrentFeedProjections)
	for i, feed := range feeds {
		i, feed := i, feed
		g.Go(func() error {
			q := datastore.NewQuery("Article").FilterField("feed_id", "=", int64(feed.ID)).KeysOnly()
			keys, err := db.client.GetAll(gctx, q, nil)
			if err != nil {
				return fmt.Errorf("failed to get article keys for feed %d: %w", feed.ID, err)
			}
			ids := make([]int64, len(keys))
			for j, k := range keys {
				ids[j] = k.ID
			}
			idsByFeed[i] = ids
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return 0, err
	}
	var articleIDs []int64
	for _, ids := range idsByFeed {
		articleIDs = append(articleIDs, ids...)
	}
	if len(articleIDs) == 0 {
		return 0, nil
	}

	var markedCount int
	_, err = db.client.RunInTransaction(ctx, func(tx *datastore.Transaction) error {
		markedCount = 0
		chunkSize := 500
		for i := 0; i < len(articleIDs); i += chunkSize {
			end := i + chunkSize
			if end > len(articleIDs) {
				end = len(articleIDs)
			}
			chunk := articleIDs[i:end]
			keys := make([]*datastore.Key, len(chunk))
			for j, aid := range chunk {
				keys[j] = datastore.NameKey("UserArticle", fmt.Sprintf("%d_%d", userID, aid), nil)
			}

			// Read existing records so the write keeps each article's star
			// and so articles already read can be skipped.
			existing := make([]UserArticleEntity, len(chunk))
			found := make([]bool, len(chunk))
			if err := tx.GetMulti(keys, existing); err != nil {
				multiErr, ok := err.(datastore.MultiError)
				if !ok {
					return fmt.Errorf("failed to read existing status batch: %w", err)
				}
				for j, singleErr := range multiErr {
					if singleErr == nil {
						found[j] = true
					} else if singleErr != datastore.ErrNoSuchEntity {
						return fmt.Errorf("failed to read existing status batch: %w", singleErr)
					}
				}
			} else {
				for j := range chunk {
					found[j] = true
				}
			}

			var writeKeys []*datastore.Key
			var writeEntities []*UserArticleEntity
			for j, aid := range chunk {
				if found[j] && existing[j].IsRead {
					continue
				}
				writeKeys = append(writeKeys, keys[j])
				writeEntities = append(writeEntities, &UserArticleEntity{
					UserID:    int64(userID),
					ArticleID: aid,
					IsRead:    true,
					IsStarred: existing[j].IsStarred,
				})
			}
			if len(writeKeys) == 0 {
				continue
			}
			if _, err := tx.PutMulti(writeKeys, writeEntities); err != nil {
				return fmt.Errorf("failed to write read status batch: %w", err)
			}
			markedCount += len(writeKeys)
		}
		return nil
	})
	if err != nil {
		return 0, fmt.Errorf("failed to mark all articles read: %w", err)
	}
	return markedCount, nil
}

func (db *DatastoreDB) GetUserUnreadCounts(userID int) (map[int]int, error) {
	defer logSlowQuery("GetUserUnreadCounts", time.Now())
	ctx, cancel := newDatastoreContext()
	defer cancel()

	userFeeds, err := db.getUserFeedsWithRetry(ctx, userID, 3, 500*time.Millisecond)
	if err != nil {
		return nil, fmt.Errorf("failed to get user feeds: %w", err)
	}

	if len(userFeeds) == 0 {
		return make(map[int]int), nil
	}

	cutoff := time.Now().UTC().Add(-unreadCountWindowDays * 24 * time.Hour)

	// Phase 1: fan out one keys-only Article query per feed in parallel.
	type feedArticleResult struct {
		feedID int
		keys   []*datastore.Key
		err    error
	}

	articleResults := make(chan feedArticleResult, len(userFeeds))
	for _, feed := range userFeeds {
		go func(feedID int) {
			q := datastore.NewQuery("Article").
				FilterField("feed_id", "=", int64(feedID)).
				FilterField("published_at", ">=", cutoff).
				KeysOnly()
			keys, err := db.client.GetAll(ctx, q, nil)
			articleResults <- feedArticleResult{feedID: feedID, keys: keys, err: err}
		}(feed.ID)
	}

	// Collect article keys, seeding each feed's count as "all recent = unread".
	unreadCounts := make(map[int]int)
	var allArticleKeys []*datastore.Key
	var articleFeedIDs []int

	for i := 0; i < len(userFeeds); i++ {
		r := <-articleResults
		if r.err != nil {
			return nil, r.err
		}
		unreadCounts[r.feedID] = len(r.keys)
		for _, k := range r.keys {
			allArticleKeys = append(allArticleKeys, k)
			articleFeedIDs = append(articleFeedIDs, r.feedID)
		}
	}

	if len(allArticleKeys) == 0 {
		return unreadCounts, nil
	}

	// Phase 2: one merged GetMulti for all UserArticle entities across every feed.
	// Articles with no UserArticle record (or IsRead=false) stay unread; IsRead=true subtracts one.
	userArticleKeys := make([]*datastore.Key, len(allArticleKeys))
	for i, ak := range allArticleKeys {
		userArticleKeys[i] = datastore.NameKey("UserArticle", fmt.Sprintf("%d_%d", userID, ak.ID), nil)
	}

	chunkSize := 1000
	for i := 0; i < len(userArticleKeys); i += chunkSize {
		end := i + chunkSize
		if end > len(userArticleKeys) {
			end = len(userArticleKeys)
		}
		chunk := userArticleKeys[i:end]
		userArticles := make([]UserArticleEntity, len(chunk))
		chunkErr := db.client.GetMulti(ctx, chunk, userArticles)

		if multiErr, ok := chunkErr.(datastore.MultiError); ok {
			for j, singleErr := range multiErr {
				if singleErr == nil && userArticles[j].IsRead {
					unreadCounts[articleFeedIDs[i+j]]--
				}
			}
		} else if chunkErr == nil {
			for j, ua := range userArticles {
				if ua.IsRead {
					unreadCounts[articleFeedIDs[i+j]]--
				}
			}
		}
		// On complete chunk failure leave all as unread (conservative).
	}

	return unreadCounts, nil
}

// countFeedArticles counts a feed's articles with a Datastore aggregation
// query, which returns only the count rather than every article key.
func (db *DatastoreDB) countFeedArticles(ctx context.Context, feedID int) (int, error) {
	q := datastore.NewQuery("Article").FilterField("feed_id", "=", int64(feedID))
	result, err := db.client.RunAggregationQuery(ctx, q.NewAggregationQuery().WithCount("count"))
	if err != nil {
		return 0, err
	}
	value, ok := result["count"].(*datastorepb.Value)
	if !ok {
		return 0, fmt.Errorf("unexpected count result type %T", result["count"])
	}
	return int(value.GetIntegerValue()), nil
}

func (db *DatastoreDB) GetTotalArticleCount(userID int) (int, error) {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	userFeeds, err := db.getUserFeedsWithRetry(ctx, userID, 3, 500*time.Millisecond)
	if err != nil {
		return 0, err
	}
	if len(userFeeds) == 0 {
		return 0, nil
	}

	type countResult struct {
		count int
		err   error
	}
	results := make(chan countResult, len(userFeeds))
	for _, feed := range userFeeds {
		go func(feedID int) {
			count, err := db.countFeedArticles(ctx, feedID)
			results <- countResult{count: count, err: err}
		}(feed.ID)
	}

	total := 0
	for range userFeeds {
		r := <-results
		if r.err != nil {
			return 0, r.err
		}
		total += r.count
	}
	return total, nil
}

// GetAccountStats retrieves user account statistics using parallel queries.
// Returns total articles, total unread, and active feeds count.
func (db *DatastoreDB) GetAccountStats(userID int) (map[string]interface{}, error) {
	defer logSlowQuery("GetAccountStats", time.Now())
	ctx, cancel := newDatastoreContext()
	defer cancel()

	userFeeds, err := db.getUserFeedsWithRetry(ctx, userID, 3, 500*time.Millisecond)
	if err != nil {
		return nil, fmt.Errorf("failed to get user feeds: %w", err)
	}

	if len(userFeeds) == 0 {
		return map[string]interface{}{
			"total_articles": 0,
			"total_unread":   0,
			"active_feeds":   0,
		}, nil
	}

	cutoff := time.Now().UTC().Add(-unreadCountWindowDays * 24 * time.Hour)

	// Phase 1: per-feed goroutines count all articles and fetch recent article keys in parallel.
	type feedData struct {
		feedID     int
		totalCount int
		recentKeys []*datastore.Key
		err        error
	}

	feedResults := make(chan feedData, len(userFeeds))
	for _, feed := range userFeeds {
		go func(feedID int) {
			totalCount, err := db.countFeedArticles(ctx, feedID)
			if err != nil {
				feedResults <- feedData{err: err}
				return
			}

			recentQ := datastore.NewQuery("Article").
				FilterField("feed_id", "=", int64(feedID)).
				FilterField("published_at", ">=", cutoff).
				KeysOnly()
			recentKeys, err := db.client.GetAll(ctx, recentQ, nil)
			if err != nil {
				feedResults <- feedData{err: err}
				return
			}

			feedResults <- feedData{feedID: feedID, totalCount: totalCount, recentKeys: recentKeys}
		}(feed.ID)
	}

	totalArticles := 0
	feedUnreadCounts := make(map[int]int)
	var allRecentKeys []*datastore.Key
	var recentKeyFeedIDs []int

	for i := 0; i < len(userFeeds); i++ {
		r := <-feedResults
		if r.err != nil {
			return nil, r.err
		}
		totalArticles += r.totalCount
		feedUnreadCounts[r.feedID] = len(r.recentKeys)
		for _, k := range r.recentKeys {
			allRecentKeys = append(allRecentKeys, k)
			recentKeyFeedIDs = append(recentKeyFeedIDs, r.feedID)
		}
	}

	// Phase 2: one merged GetMulti for all UserArticle entities across every feed.
	if len(allRecentKeys) > 0 {
		userArticleKeys := make([]*datastore.Key, len(allRecentKeys))
		for i, ak := range allRecentKeys {
			userArticleKeys[i] = datastore.NameKey("UserArticle", fmt.Sprintf("%d_%d", userID, ak.ID), nil)
		}

		chunkSize := 1000
		for i := 0; i < len(userArticleKeys); i += chunkSize {
			end := i + chunkSize
			if end > len(userArticleKeys) {
				end = len(userArticleKeys)
			}
			chunk := userArticleKeys[i:end]
			userArticles := make([]UserArticleEntity, len(chunk))
			chunkErr := db.client.GetMulti(ctx, chunk, userArticles)

			if multiErr, ok := chunkErr.(datastore.MultiError); ok {
				for j, singleErr := range multiErr {
					if singleErr == nil && userArticles[j].IsRead {
						feedUnreadCounts[recentKeyFeedIDs[i+j]]--
					}
				}
			} else if chunkErr == nil {
				for j, ua := range userArticles {
					if ua.IsRead {
						feedUnreadCounts[recentKeyFeedIDs[i+j]]--
					}
				}
			}
		}
	}

	totalUnread := 0
	activeFeeds := 0
	for _, count := range feedUnreadCounts {
		totalUnread += count
		if count > 0 {
			activeFeeds++
		}
	}

	return map[string]interface{}{
		"total_articles": totalArticles,
		"total_unread":   totalUnread,
		"active_feeds":   activeFeeds,
	}, nil
}

// GetUserArticleHistoryPage returns up to limit of userID's UserArticle
// records, joined to their articles, starting at cursor. The returned cursor is
// empty after the last page. Records whose article has been deleted keep their
// read/starred state with empty article fields.
//
// Article entities carry full content, so keep limit modest (a few hundred) to
// bound memory per page.
func (db *DatastoreDB) GetUserArticleHistoryPage(userID int, cursor string, limit int) ([]UserArticleRecord, string, error) {
	defer logSlowQuery("GetUserArticleHistoryPage", time.Now())
	ctx, cancel := newDatastoreContext()
	defer cancel()

	query := datastore.NewQuery("UserArticle").FilterField("user_id", "=", int64(userID)).Limit(limit)
	if cursor != "" {
		start, err := datastore.DecodeCursor(cursor)
		if err != nil {
			return nil, "", fmt.Errorf("invalid cursor: %w", err)
		}
		query = query.Start(start)
	}

	var entities []UserArticleEntity
	it := db.client.Run(ctx, query)
	for {
		var entity UserArticleEntity
		_, err := it.Next(&entity)
		if err == iterator.Done {
			break
		}
		if err != nil {
			return nil, "", fmt.Errorf("failed to query user articles: %w", err)
		}
		entities = append(entities, entity)
	}

	if len(entities) == 0 {
		return []UserArticleRecord{}, "", nil
	}

	articleKeys := make([]*datastore.Key, len(entities))
	for i, entity := range entities {
		articleKeys[i] = datastore.IDKey("Article", entity.ArticleID, nil)
	}
	articles := make([]ArticleEntity, len(articleKeys))
	if err := db.client.GetMulti(ctx, articleKeys, articles); err != nil {
		multiErr, ok := err.(datastore.MultiError)
		if !ok {
			return nil, "", fmt.Errorf("failed to get articles: %w", err)
		}
		for _, singleErr := range multiErr {
			if singleErr != nil && singleErr != datastore.ErrNoSuchEntity {
				return nil, "", fmt.Errorf("failed to get articles: %w", singleErr)
			}
		}
	}

	records := make([]UserArticleRecord, len(entities))
	for i, entity := range entities {
		records[i] = UserArticleRecord{
			ArticleID:   int(entity.ArticleID),
			FeedID:      int(articles[i].FeedID),
			Title:       articles[i].Title,
			URL:         articles[i].URL,
			PublishedAt: articles[i].PublishedAt,
			IsRead:      entity.IsRead,
			IsStarred:   entity.IsStarred,
		}
	}

	next := ""
	if len(entities) == limit {
		nextCursor, err := it.Cursor()
		if err != nil {
			return nil, "", fmt.Errorf("failed to get cursor: %w", err)
		}
		next = nextCursor.String()
	}
	return records, next, nil
}

// CleanupOrphanedUserArticles removes UserArticle entities that reference articles from feeds
// the user is no longer subscribed to. Only cleans up articles older than the specified number of days.
// Returns the number of records deleted.
//
// Each page gets its own datastoreTimeout budget instead of sharing one for the whole run, and
// article/subscription lookups within a page are batched with GetMulti instead of one Get per
// candidate. A single shared 30s deadline plus per-key round trips (up to two Datastore Gets for
// every one of up to 500 keys in a page) reliably timed out once orphaned-article volume grew -
// see gr-dnhv, discovered when this started failing every real cron run in production.
func (db *DatastoreDB) CleanupOrphanedUserArticles(olderThanDays int) (int, error) {
	defer logSlowQuery("CleanupOrphanedUserArticles", time.Now())
	deletedCount := 0
	cutoffDate := time.Now().AddDate(0, 0, -olderThanDays)

	const batchSize = 500
	var cursor *datastore.Cursor

	for {
		ctx, cancel := newDatastoreContext()

		query := datastore.NewQuery("UserArticle").KeysOnly().Limit(batchSize)
		if cursor != nil {
			query = query.Start(*cursor)
		}

		var keys []*datastore.Key
		it := db.client.Run(ctx, query)
		for {
			key, err := it.Next(nil)
			if err == iterator.Done {
				break
			}
			if err != nil {
				cancel()
				return deletedCount, fmt.Errorf("failed to query user articles: %w", err)
			}
			keys = append(keys, key)
		}

		if len(keys) == 0 {
			cancel()
			break
		}

		deleted, err := db.deleteOrphanedUserArticlesBatch(ctx, keys, olderThanDays, cutoffDate)
		deletedCount += deleted
		if err != nil {
			cancel()
			// Report what was deleted before the failure so callers (and
			// Cloud Tasks' retry policy) see this as a failed run rather
			// than a successful one with an undercounted total.
			return deletedCount, err
		}

		morePages := len(keys) == batchSize
		var nextCursor datastore.Cursor
		if morePages {
			nextCursor, err = it.Cursor()
		}
		cancel()
		if !morePages || err != nil {
			break
		}
		cursor = &nextCursor
	}

	return deletedCount, nil
}

// deleteOrphanedUserArticlesBatch resolves and deletes the orphaned entries within one page of
// UserArticle keys, batching the Article/UserFeed existence checks with GetMulti instead of two
// Datastore round trips per candidate key.
func (db *DatastoreDB) deleteOrphanedUserArticlesBatch(ctx context.Context, keys []*datastore.Key, olderThanDays int, cutoffDate time.Time) (int, error) {
	type candidate struct {
		key       *datastore.Key
		userID    int64
		articleID int64
	}

	candidates := make([]candidate, 0, len(keys))
	articleKeys := make([]*datastore.Key, 0, len(keys))
	for _, key := range keys {
		// Parse user_id and article_id from the key name (format: "userID_articleID")
		var userID, articleID int64
		if _, err := fmt.Sscanf(key.Name, "%d_%d", &userID, &articleID); err != nil {
			continue // Skip malformed keys
		}
		candidates = append(candidates, candidate{key: key, userID: userID, articleID: articleID})
		articleKeys = append(articleKeys, datastore.IDKey("Article", articleID, nil))
	}

	if len(candidates) == 0 {
		return 0, nil
	}

	articles := make([]ArticleEntity, len(articleKeys))
	var articleErrs datastore.MultiError
	if err := db.client.GetMulti(ctx, articleKeys, articles); err != nil && !errors.As(err, &articleErrs) {
		return 0, fmt.Errorf("failed to batch-get articles: %w", err)
	}

	var keysToDelete []*datastore.Key
	userFeedKeys := make([]*datastore.Key, 0, len(candidates))
	pending := make([]candidate, 0, len(candidates)) // candidates awaiting a UserFeed check, aligned with userFeedKeys

	for i, c := range candidates {
		if articleErrs != nil && articleErrs[i] != nil {
			// Article doesn't exist (or failed to load), definitely orphaned.
			keysToDelete = append(keysToDelete, c.key)
			continue
		}
		article := articles[i]
		if olderThanDays > 0 && article.CreatedAt.After(cutoffDate) {
			continue // Too recent, skip
		}
		userFeedKeys = append(userFeedKeys, datastore.NameKey("UserFeed", fmt.Sprintf("%d_%d", c.userID, article.FeedID), nil))
		pending = append(pending, c)
	}

	if len(userFeedKeys) > 0 {
		userFeeds := make([]UserFeedEntity, len(userFeedKeys))
		var userFeedErrs datastore.MultiError
		if err := db.client.GetMulti(ctx, userFeedKeys, userFeeds); err != nil && !errors.As(err, &userFeedErrs) {
			return 0, fmt.Errorf("failed to batch-get user feeds: %w", err)
		}
		for i, c := range pending {
			if userFeedErrs != nil && userFeedErrs[i] == datastore.ErrNoSuchEntity {
				// User is not subscribed, this is orphaned.
				keysToDelete = append(keysToDelete, c.key)
			}
			// Any other outcome (nil, or a non-not-found error): user is still subscribed
			// or the check was inconclusive, so leave it for the next run.
		}
	}

	if len(keysToDelete) == 0 {
		return 0, nil
	}

	if err := db.client.DeleteMulti(ctx, keysToDelete); err != nil {
		return 0, fmt.Errorf("failed to delete orphaned user articles: %w", err)
	}
	return len(keysToDelete), nil
}

// getUserFeedsWithRetry gets user feeds with retry logic to handle eventual consistency.
// It reads straight from Datastore on every attempt, bypassing the GetUserFeeds cache,
// since a cache hit would just return the same (possibly stale) result on every retry.
func (db *DatastoreDB) getUserFeedsWithRetry(ctx context.Context, userID int, maxRetries int, delay time.Duration) ([]Feed, error) {
	var lastFeeds []Feed
	var lastErr error

	for attempt := 0; attempt <= maxRetries; attempt++ {
		feeds, err := db.fetchUserFeeds(userID)
		if err != nil {
			lastErr = err
			if attempt < maxRetries {
				time.Sleep(delay)
				continue
			}
			return nil, lastErr
		}

		// If we got feeds on the first attempt or same number as previous, return
		if attempt == 0 || len(feeds) >= len(lastFeeds) {
			return feeds, nil
		}

		// If we got fewer feeds than before, retry (might be consistency issue)
		lastFeeds = feeds
		if attempt < maxRetries {
			time.Sleep(delay)
		}
	}

	// Return the last result we got
	return lastFeeds, lastErr
}

func (db *DatastoreDB) GetAllUserFeeds() ([]Feed, error) {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	// Query for all user feed relationships
	query := datastore.NewQuery("UserFeed")
	var userFeedEntities []UserFeedEntity
	_, err := db.client.GetAll(ctx, query, &userFeedEntities)
	if err != nil {
		return nil, fmt.Errorf("failed to query user feeds: %w", err)
	}

	// Collect unique feed IDs preserving insertion order for deterministic output
	seen := make(map[int64]bool)
	var uniqueIDs []int64
	for _, userFeed := range userFeedEntities {
		if !seen[userFeed.FeedID] {
			seen[userFeed.FeedID] = true
			uniqueIDs = append(uniqueIDs, userFeed.FeedID)
		}
	}

	if len(uniqueIDs) == 0 {
		return nil, nil
	}

	// Build keys and fetch all feeds in a single batch read instead of N round trips
	keys := make([]*datastore.Key, len(uniqueIDs))
	entities := make([]FeedEntity, len(uniqueIDs))
	for i, id := range uniqueIDs {
		keys[i] = datastore.IDKey("Feed", id, nil)
	}

	errs := db.client.GetMulti(ctx, keys, entities)
	// GetMulti returns a MultiError when some (but not all) keys are missing.
	// Treat individual ErrNoSuchEntity as non-fatal; propagate other errors.
	var multiErr datastore.MultiError
	if errs != nil && !errors.As(errs, &multiErr) {
		return nil, fmt.Errorf("failed to batch-get user feeds: %w", errs)
	}

	var feeds []Feed
	for i, entity := range entities {
		if multiErr != nil && multiErr[i] != nil {
			if multiErr[i] != datastore.ErrNoSuchEntity {
				log.Printf("Error fetching feed %d: %v", uniqueIDs[i], multiErr[i])
			}
			continue
		}
		entity.ID = keys[i].ID
		feeds = append(feeds, Feed{
			ID:                    int(entity.ID),
			Title:                 entity.Title,
			URL:                   entity.URL,
			Description:           entity.Description,
			CreatedAt:             entity.CreatedAt,
			UpdatedAt:             entity.UpdatedAt,
			LastFetch:             entity.LastFetch,
			LastChecked:           entity.LastChecked,
			LastHadNewContent:     entity.LastHadNewContent,
			AverageUpdateInterval: entity.AverageUpdateInterval,
			ETag:                  entity.ETag,
			LastModified:          entity.LastModified,
		})
	}

	return feeds, nil
}

// updateUser applies mutate to the User entity with the given ID in a
// transaction. A plain Get then Put would recreate a user that
// DeleteUserAccount removed between the two calls. Inside a transaction the
// read locks the user, so a concurrent delete either waits for this write to
// commit or, if it committed first, makes the Get fail. It returns an error
// wrapping ErrUserNotFound if the user does not exist.
func (db *DatastoreDB) updateUser(userID int, mutate func(*UserEntity) error) error {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	key := datastore.IDKey("User", int64(userID), nil)
	_, err := db.client.RunInTransaction(ctx, func(tx *datastore.Transaction) error {
		var entity UserEntity
		if err := tx.Get(key, &entity); err != nil {
			if errors.Is(err, datastore.ErrNoSuchEntity) {
				return fmt.Errorf("failed to get user: %w: %w", ErrUserNotFound, err)
			}
			return fmt.Errorf("failed to get user: %w", err)
		}
		if err := mutate(&entity); err != nil {
			return err
		}
		if db.beforeUserPut != nil {
			db.beforeUserPut()
		}
		if _, err := tx.Put(key, &entity); err != nil {
			return fmt.Errorf("failed to save user: %w", err)
		}
		return nil
	})
	return err
}

// Subscription management methods
func (db *DatastoreDB) UpdateUserSubscription(userID int, status, subscriptionID string, lastPaymentDate, nextBillingDate time.Time) error {
	err := db.updateUser(userID, func(entity *UserEntity) error {
		entity.SubscriptionStatus = status
		entity.SubscriptionID = subscriptionID
		entity.LastPaymentDate = lastPaymentDate
		entity.NextBillingDate = nextBillingDate
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to update user subscription: %w", err)
	}
	return nil
}

func (db *DatastoreDB) IsUserSubscriptionActive(userID int) (bool, error) {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	key := datastore.IDKey("User", int64(userID), nil)
	var entity UserEntity
	if err := db.client.Get(ctx, key, &entity); err != nil {
		return false, fmt.Errorf("failed to get user: %w", err)
	}

	// User is active if:
	// 1. They're an admin user (unlimited access), OR
	// 2. They have an active paid subscription, OR
	// 3. They're on trial and trial hasn't expired, OR
	// 4. They have free months remaining
	if entity.IsAdmin {
		return true, nil
	}

	if entity.SubscriptionStatus == "active" {
		return true, nil
	}

	if entity.SubscriptionStatus == "trial" && time.Now().Before(entity.TrialEndsAt) {
		return true, nil
	}

	if entity.FreeMonthsRemaining > 0 {
		return true, nil
	}

	return false, nil
}

func (db *DatastoreDB) GetUserFeedCount(userID int) (int, error) {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	// Use Count() instead of GetAll for better performance
	query := datastore.NewQuery("UserFeed").FilterField("user_id", "=", int64(userID))
	count, err := db.client.Count(ctx, query)
	if err != nil {
		return 0, fmt.Errorf("failed to get user feed count: %w", err)
	}

	return count, nil
}

// Admin management methods
func (db *DatastoreDB) SetUserAdminAtomic(targetID, callerID int, isAdmin bool) error {
	if targetID == callerID && !isAdmin {
		return fmt.Errorf("failed to set user admin status: %w", ErrSelfDemotion)
	}
	if err := db.SetUserAdmin(targetID, isAdmin); err != nil {
		return fmt.Errorf("failed to set user admin status: %w", err)
	}
	return nil
}

func (db *DatastoreDB) SetUserAdmin(userID int, isAdmin bool) error {
	err := db.updateUser(userID, func(user *UserEntity) error {
		user.IsAdmin = isAdmin
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to update user admin status: %w", err)
	}
	return nil
}

func (db *DatastoreDB) GrantFreeMonths(userID int, months int) error {
	err := db.updateUser(userID, func(user *UserEntity) error {
		user.FreeMonthsRemaining += months
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to update user free months: %w", err)
	}
	return nil
}

// SetDeletionRequestedAt records that userID asked to delete their account, so
// that a deletion left incomplete by an outage is retried by the data
// retention run and a re-sign-in before it completes is refused.
func (db *DatastoreDB) SetDeletionRequestedAt(userID int, at time.Time) error {
	err := db.updateUser(userID, func(user *UserEntity) error {
		user.DeletionRequestedAt = at
		return nil
	})
	if err != nil {
		return fmt.Errorf("failed to set deletion requested time: %w", err)
	}
	return nil
}

func (db *DatastoreDB) GetUserByEmail(email string) (*User, error) {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	query := datastore.NewQuery("User").FilterField("email", "=", email).Limit(1)

	var users []UserEntity
	keys, err := db.client.GetAll(ctx, query, &users)
	if err != nil {
		return nil, fmt.Errorf("failed to query user by email: %w", err)
	}

	if len(users) == 0 {
		return nil, fmt.Errorf("user not found")
	}

	user := users[0]
	user.ID = keys[0].ID

	maxArticles := user.MaxArticlesOnFeedAdd
	if maxArticles == 0 {
		maxArticles = 100 // Default for existing users
	}

	return &User{
		ID:                   int(user.ID),
		GoogleID:             user.GoogleID,
		Email:                user.Email,
		Name:                 user.Name,
		Avatar:               user.Avatar,
		CreatedAt:            user.CreatedAt,
		SubscriptionStatus:   user.SubscriptionStatus,
		SubscriptionID:       user.SubscriptionID,
		TrialEndsAt:          user.TrialEndsAt,
		LastPaymentDate:      user.LastPaymentDate,
		NextBillingDate:      user.NextBillingDate,
		IsAdmin:              user.IsAdmin,
		FreeMonthsRemaining:  user.FreeMonthsRemaining,
		MaxArticlesOnFeedAdd: maxArticles,
		DeletionRequestedAt:  user.DeletionRequestedAt,
	}, nil
}

// Session methods for Datastore
func (db *DatastoreDB) CreateSession(session *Session) error {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	entity := &SessionEntity{
		ID:        session.ID,
		UserID:    int64(session.UserID),
		CreatedAt: session.CreatedAt,
		ExpiresAt: session.ExpiresAt,
	}

	key := datastore.NameKey("Session", session.ID, nil)
	if _, err := db.client.Put(ctx, key, entity); err != nil {
		return fmt.Errorf("failed to create session: %w", err)
	}
	return nil
}

func (db *DatastoreDB) GetSession(sessionID string) (*Session, error) {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	key := datastore.NameKey("Session", sessionID, nil)
	var entity SessionEntity

	err := db.client.Get(ctx, key, &entity)
	if err == datastore.ErrNoSuchEntity {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("failed to get session: %w", err)
	}

	entity.ID = sessionID

	return &Session{
		ID:        entity.ID,
		UserID:    int(entity.UserID),
		CreatedAt: entity.CreatedAt,
		ExpiresAt: entity.ExpiresAt,
	}, nil
}

func (db *DatastoreDB) UpdateSessionExpiry(sessionID string, newExpiry time.Time) error {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	key := datastore.NameKey("Session", sessionID, nil)

	// Get existing session first
	var entity SessionEntity
	if err := db.client.Get(ctx, key, &entity); err != nil {
		return fmt.Errorf("failed to get session for expiry update: %w", err)
	}

	// Update expiry
	entity.ExpiresAt = newExpiry

	// Save back to Datastore
	if _, err := db.client.Put(ctx, key, &entity); err != nil {
		return fmt.Errorf("failed to update session expiry: %w", err)
	}
	return nil
}

func (db *DatastoreDB) DeleteSession(sessionID string) error {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	key := datastore.NameKey("Session", sessionID, nil)
	if err := db.client.Delete(ctx, key); err != nil {
		return fmt.Errorf("failed to delete session: %w", err)
	}
	return nil
}

func (db *DatastoreDB) DeleteExpiredSessions() error {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	// Query for expired sessions
	query := datastore.NewQuery("Session").FilterField("expires_at", "<", time.Now()).KeysOnly()

	keys, err := db.client.GetAll(ctx, query, nil)
	if err != nil {
		return fmt.Errorf("failed to query expired sessions: %w", err)
	}

	// Delete expired sessions in batches
	if len(keys) > 0 {
		if err := db.client.DeleteMulti(ctx, keys); err != nil {
			return fmt.Errorf("failed to delete expired sessions: %w", err)
		}
	}

	return nil
}

// GetUserSessions returns every session belonging to userID, oldest first.
func (db *DatastoreDB) GetUserSessions(userID int) ([]Session, error) {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	query := datastore.NewQuery("Session").FilterField("user_id", "=", int64(userID))
	var entities []SessionEntity
	keys, err := db.client.GetAll(ctx, query, &entities)
	if err != nil {
		return nil, fmt.Errorf("failed to query user sessions: %w", err)
	}

	sessions := make([]Session, len(entities))
	for i, entity := range entities {
		sessions[i] = Session{
			ID:        keys[i].Name,
			UserID:    int(entity.UserID),
			CreatedAt: entity.CreatedAt,
			ExpiresAt: entity.ExpiresAt,
		}
	}
	sort.Slice(sessions, func(i, j int) bool { return sessions[i].CreatedAt.Before(sessions[j].CreatedAt) })
	return sessions, nil
}

// DeleteUserSessions deletes every session belonging to userID.
func (db *DatastoreDB) DeleteUserSessions(userID int) error {
	query := datastore.NewQuery("Session").FilterField("user_id", "=", int64(userID)).KeysOnly()
	return db.deleteAllMatching(query, "sessions")
}

// deleteAllMatching deletes every entity matched by a keys-only query, in
// batches that each get their own timeout, so that a large result set (a
// heavy reader's UserArticle records) cannot exhaust a single deadline.
func (db *DatastoreDB) deleteAllMatching(query *datastore.Query, what string) error {
	const batchSize = 500
	for {
		ctx, cancel := newDatastoreContext()
		keys, err := db.client.GetAll(ctx, query.Limit(batchSize), nil)
		if err != nil {
			cancel()
			return fmt.Errorf("failed to query %s: %w", what, err)
		}
		if len(keys) > 0 {
			err = db.client.DeleteMulti(ctx, keys)
		}
		cancel()
		if err != nil {
			return fmt.Errorf("failed to delete %s: %w", what, err)
		}
		if len(keys) < batchSize {
			return nil
		}
	}
}

// DeleteUserAccount deletes userID's account and everything tied to it:
// UserArticle, UserFeed, Session, and UserActivity entities, then the User
// entity last, so a failure partway leaves an account that a retry can finish
// deleting. Audit log entries are kept for the admin trail but pseudonymized:
// the user's email is replaced, and the IP address of actions the user
// performed as an admin is cleared. Shared Feed and Article entities are
// untouched. Deleting an account that is already gone succeeds.
func (db *DatastoreDB) DeleteUserAccount(userID int) error {
	defer logSlowQuery("DeleteUserAccount", time.Now())
	uid := int64(userID)

	for _, kind := range []string{"UserArticle", "UserFeed", "Session"} {
		query := datastore.NewQuery(kind).FilterField("user_id", "=", uid).KeysOnly()
		if err := db.deleteAllMatching(query, kind); err != nil {
			return err
		}
	}
	db.userFeeds.invalidate(userID)

	activityCtx, activityCancel := newDatastoreContext()
	err := db.client.Delete(activityCtx, datastore.IDKey("UserActivity", uid, nil))
	activityCancel()
	if err != nil {
		return fmt.Errorf("failed to delete user activity: %w", err)
	}

	pseudonym := DeletedUserPseudonym(userID)
	if err := db.updateAuditLogs("target_user_id", uid, func(e *AuditLogEntity) {
		e.TargetUserEmail = pseudonym
	}); err != nil {
		return err
	}
	if err := db.updateAuditLogs("admin_user_id", uid, func(e *AuditLogEntity) {
		e.AdminEmail = pseudonym
		e.IPAddress = ""
	}); err != nil {
		return err
	}

	// The index entity holds the raw Google ID, so it goes with the user, in
	// one transaction so a failure cannot leave it behind once the user, and
	// with it the Google ID needed to find it, is gone.
	ctx, cancel := newDatastoreContext()
	defer cancel()
	userKey := datastore.IDKey("User", uid, nil)
	_, err = db.client.RunInTransaction(ctx, func(tx *datastore.Transaction) error {
		var user UserEntity
		err := tx.Get(userKey, &user)
		if err == datastore.ErrNoSuchEntity {
			return nil
		}
		if err != nil {
			return err
		}
		keys := []*datastore.Key{userKey}
		if user.GoogleID != "" {
			indexKey := googleIDIndexKey(user.GoogleID)
			var index GoogleIDIndexEntity
			switch err := tx.Get(indexKey, &index); {
			case err == nil && index.UserID == uid:
				keys = append(keys, indexKey)
			case err != nil && err != datastore.ErrNoSuchEntity:
				return err
			}
		}
		return tx.DeleteMulti(keys)
	})
	if err != nil {
		return fmt.Errorf("failed to delete user: %w", err)
	}
	return nil
}

// updateAuditLogs applies update to every AuditLog entity whose field equals
// userID, in batches.
func (db *DatastoreDB) updateAuditLogs(field string, userID int64, update func(*AuditLogEntity)) error {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	var entities []AuditLogEntity
	keys, err := db.client.GetAll(ctx, datastore.NewQuery("AuditLog").FilterField(field, "=", userID), &entities)
	if err != nil {
		return fmt.Errorf("failed to query audit logs: %w", err)
	}
	for i := range entities {
		update(&entities[i])
	}

	const batchSize = 500
	for start := 0; start < len(keys); start += batchSize {
		end := min(start+batchSize, len(keys))
		if _, err := db.client.PutMulti(ctx, keys[start:end], entities[start:end]); err != nil {
			return fmt.Errorf("failed to update audit logs: %w", err)
		}
	}
	return nil
}

// UserActivityEntity records when a user was last active, keyed by user ID.
// It is kept apart from UserEntity so that the at-most-daily activity write
// never races with other updates to the user record.
type UserActivityEntity struct {
	LastSeenAt time.Time `datastore:"last_seen_at"`
}

func (db *DatastoreDB) RecordUserActivity(userID int, at time.Time) error {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	key := datastore.IDKey("UserActivity", int64(userID), nil)
	if _, err := db.client.Put(ctx, key, &UserActivityEntity{LastSeenAt: at}); err != nil {
		return fmt.Errorf("failed to record user activity: %w", err)
	}
	return nil
}

// GetUserLastSeen returns when userID was last active, or the zero time if no
// activity has been recorded.
func (db *DatastoreDB) GetUserLastSeen(userID int) (time.Time, error) {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	var entity UserActivityEntity
	err := db.client.Get(ctx, datastore.IDKey("UserActivity", int64(userID), nil), &entity)
	if err == datastore.ErrNoSuchEntity {
		return time.Time{}, nil
	}
	if err != nil {
		return time.Time{}, fmt.Errorf("failed to get user activity: %w", err)
	}
	return entity.LastSeenAt, nil
}

// GetUserRetentionInfo loads every user with their last-activity time. It
// reads all User and UserActivity entities in two queries, which suits a
// monthly job at GoRead2's scale.
func (db *DatastoreDB) GetUserRetentionInfo() ([]UserRetentionInfo, error) {
	defer logSlowQuery("GetUserRetentionInfo", time.Now())
	ctx, cancel := newDatastoreContext()
	defer cancel()

	var users []UserEntity
	userKeys, err := db.client.GetAll(ctx, datastore.NewQuery("User"), &users)
	if err != nil {
		return nil, fmt.Errorf("failed to query users: %w", err)
	}

	var activities []UserActivityEntity
	activityKeys, err := db.client.GetAll(ctx, datastore.NewQuery("UserActivity"), &activities)
	if err != nil {
		return nil, fmt.Errorf("failed to query user activity: %w", err)
	}
	lastSeen := make(map[int64]time.Time, len(activities))
	for i, key := range activityKeys {
		lastSeen[key.ID] = activities[i].LastSeenAt
	}

	infos := make([]UserRetentionInfo, len(users))
	for i, user := range users {
		trialEndsAt := user.TrialEndsAt
		if trialEndsAt.IsZero() {
			trialEndsAt = user.CreatedAt.AddDate(0, 0, 30)
		}
		infos[i] = UserRetentionInfo{
			UserID:              int(userKeys[i].ID),
			SubscriptionStatus:  user.SubscriptionStatus,
			IsAdmin:             user.IsAdmin,
			FreeMonthsRemaining: user.FreeMonthsRemaining,
			CreatedAt:           user.CreatedAt,
			TrialEndsAt:         trialEndsAt,
			LastSeenAt:          lastSeen[userKeys[i].ID],
			DeletionRequestedAt: user.DeletionRequestedAt,
		}
	}
	return infos, nil
}

// GetAllUserFeedSubscriptions returns every user's feed subscriptions.
func (db *DatastoreDB) GetAllUserFeedSubscriptions() ([]UserFeed, error) {
	defer logSlowQuery("GetAllUserFeedSubscriptions", time.Now())
	ctx, cancel := newDatastoreContext()
	defer cancel()

	var entities []UserFeedEntity
	if _, err := db.client.GetAll(ctx, datastore.NewQuery("UserFeed"), &entities); err != nil {
		return nil, fmt.Errorf("failed to query user feeds: %w", err)
	}
	subs := make([]UserFeed, len(entities))
	for i, entity := range entities {
		subs[i] = UserFeed{UserID: int(entity.UserID), FeedID: int(entity.FeedID)}
	}
	return subs, nil
}

// ClearAuditLogIPsBefore blanks the IP address of AuditLog entities older
// than cutoff and returns how many entities changed. It queries only entities
// that still have an IP address, then filters by timestamp in memory, since
// Datastore allows an inequality filter on only one property without a
// composite index. Each run therefore reads about the last 12 months of
// entries, not the whole history of already-cleared ones, and an entry a
// failed run missed is still found by the next one.
func (db *DatastoreDB) ClearAuditLogIPsBefore(cutoff time.Time) (int, error) {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	var entities []AuditLogEntity
	keys, err := db.client.GetAll(ctx, datastore.NewQuery("AuditLog").FilterField("ip_address", ">", ""), &entities)
	if err != nil {
		return 0, fmt.Errorf("failed to query audit logs: %w", err)
	}

	var changedKeys []*datastore.Key
	var changed []AuditLogEntity
	for i, entity := range entities {
		if entity.IPAddress == "" || !entity.Timestamp.Before(cutoff) {
			continue
		}
		entity.IPAddress = ""
		changedKeys = append(changedKeys, keys[i])
		changed = append(changed, entity)
	}

	const batchSize = 500
	for start := 0; start < len(changedKeys); start += batchSize {
		end := min(start+batchSize, len(changedKeys))
		if _, err := db.client.PutMulti(ctx, changedKeys[start:end], changed[start:end]); err != nil {
			return start, fmt.Errorf("failed to update audit logs: %w", err)
		}
	}
	return len(changedKeys), nil
}

// AccountTombstoneEntity marks a deleted account so that signing in again
// with the same Google account does not start a new free trial. It is keyed
// by an HMAC of the Google ID and holds nothing else that identifies the user.
// ExpiresAt is zero for a tombstone that never expires, which includes every
// tombstone written before expiry existed; DeleteExpiredAccountTombstones
// excludes those by querying only expiries after the Unix epoch.
type AccountTombstoneEntity struct {
	DeletedAt time.Time `datastore:"deleted_at"`
	ExpiresAt time.Time `datastore:"expires_at"`
}

func (db *DatastoreDB) CreateAccountTombstone(id string, expiresAt time.Time) error {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	key := datastore.NameKey("AccountTombstone", id, nil)
	_, err := db.client.RunInTransaction(ctx, func(tx *datastore.Transaction) error {
		var existing AccountTombstoneEntity
		err := tx.Get(key, &existing)
		switch {
		case err == datastore.ErrNoSuchEntity:
		case err != nil:
			return err
		case existing.ExpiresAt.IsZero():
			expiresAt = time.Time{} // never shorten a permanent tombstone
		case !expiresAt.IsZero() && existing.ExpiresAt.After(expiresAt):
			expiresAt = existing.ExpiresAt
		}
		_, err = tx.Put(key, &AccountTombstoneEntity{DeletedAt: time.Now(), ExpiresAt: expiresAt})
		return err
	})
	if err != nil {
		return fmt.Errorf("failed to create account tombstone: %w", err)
	}
	return nil
}

func (db *DatastoreDB) DeleteExpiredAccountTombstones(now time.Time) (int, error) {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	query := datastore.NewQuery("AccountTombstone").
		FilterField("expires_at", ">", time.Unix(0, 0)).
		FilterField("expires_at", "<=", now).
		KeysOnly()
	keys, err := db.client.GetAll(ctx, query, nil)
	if err != nil {
		return 0, fmt.Errorf("failed to query expired account tombstones: %w", err)
	}

	const batchSize = 500
	for start := 0; start < len(keys); start += batchSize {
		end := min(start+batchSize, len(keys))
		if err := db.client.DeleteMulti(ctx, keys[start:end]); err != nil {
			return start, fmt.Errorf("failed to delete expired account tombstones: %w", err)
		}
	}
	return len(keys), nil
}

func (db *DatastoreDB) HasAccountTombstone(id string) (bool, error) {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	var entity AccountTombstoneEntity
	err := db.client.Get(ctx, datastore.NameKey("AccountTombstone", id, nil), &entity)
	if err == datastore.ErrNoSuchEntity {
		return false, nil
	}
	if err != nil {
		return false, fmt.Errorf("failed to get account tombstone: %w", err)
	}
	return entity.ExpiresAt.IsZero() || entity.ExpiresAt.After(time.Now()), nil
}

// Audit log methods for Datastore
func (db *DatastoreDB) CreateAuditLog(log *AuditLog) error {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	entity := &AuditLogEntity{
		Timestamp:        log.Timestamp,
		AdminUserID:      int64(log.AdminUserID),
		AdminEmail:       log.AdminEmail,
		OperationType:    log.OperationType,
		TargetUserID:     int64(log.TargetUserID),
		TargetUserEmail:  log.TargetUserEmail,
		OperationDetails: log.OperationDetails,
		IPAddress:        log.IPAddress,
		Result:           log.Result,
		ErrorMessage:     log.ErrorMessage,
	}

	key := datastore.IncompleteKey("AuditLog", nil)
	key, err := db.client.Put(ctx, key, entity)
	if err != nil {
		return fmt.Errorf("failed to save audit log: %w", err)
	}

	log.ID = int(key.ID)
	return nil
}

func (db *DatastoreDB) GetAuditLogs(limit, offset int, filters map[string]interface{}) ([]AuditLog, error) {
	ctx, cancel := newDatastoreContext()
	defer cancel()

	query := datastore.NewQuery("AuditLog").Order("-timestamp")

	// Apply filters
	if userID, ok := filters["admin_user_id"]; ok {
		query = query.FilterField("admin_user_id", "=", int64(userID.(int)))
	}
	if targetUserID, ok := filters["target_user_id"]; ok {
		query = query.FilterField("target_user_id", "=", int64(targetUserID.(int)))
	}
	if opType, ok := filters["operation_type"]; ok {
		query = query.FilterField("operation_type", "=", opType.(string))
	}

	// Apply limit and offset
	query = query.Limit(limit).Offset(offset)

	var entities []AuditLogEntity
	keys, err := db.client.GetAll(ctx, query, &entities)
	if err != nil {
		return nil, fmt.Errorf("failed to get audit logs: %w", err)
	}

	logs := make([]AuditLog, len(entities))
	for i, entity := range entities {
		entity.ID = keys[i].ID
		logs[i] = AuditLog{
			ID:               int(entity.ID),
			Timestamp:        entity.Timestamp,
			AdminUserID:      int(entity.AdminUserID),
			AdminEmail:       entity.AdminEmail,
			OperationType:    entity.OperationType,
			TargetUserID:     int(entity.TargetUserID),
			TargetUserEmail:  entity.TargetUserEmail,
			OperationDetails: entity.OperationDetails,
			IPAddress:        entity.IPAddress,
			Result:           entity.Result,
			ErrorMessage:     entity.ErrorMessage,
		}
	}

	return logs, nil
}
