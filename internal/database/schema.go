package database

import (
	"database/sql"
	"errors"
	"fmt"
	"log"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/mattn/go-sqlite3"
)

var ErrSelfDemotion = errors.New("cannot remove your own admin privileges")

// ErrArticleAccessDenied is returned when a user attempts to read or mutate
// per-user state (read/starred status) for an article belonging to a feed
// they are not subscribed to.
var ErrArticleAccessDenied = errors.New("not subscribed to this article's feed")

// ErrUserNotFound is wrapped by GetUserByID and GetUserByGoogleID when no user
// matches. Callers that create a user on a miss must check for it with
// errors.Is rather than treating every lookup error as a miss.
var ErrUserNotFound = errors.New("user not found")

// ErrGoogleIDTaken is returned by CreateUser when an account already exists
// for the Google ID, which happens when two first sign-ins for the same
// Google account race. The caller should look the account up instead.
var ErrGoogleIDTaken = errors.New("an account already exists for this Google ID")

// paginationOverfetch is added to the requested limit to detect whether more results exist.
// If len(results) > requested limit, there is a next page; results are then trimmed to limit.
const paginationOverfetch = 1

// ArticlePaginationResult contains paginated articles and a cursor for the next page
type ArticlePaginationResult struct {
	Articles   []Article
	NextCursor string // Empty string means no more results
}

type Database interface {
	// User methods
	CreateUser(user *User) error
	GetUserByGoogleID(googleID string) (*User, error)
	GetUserByID(userID int) (*User, error)
	UpdateUserSubscription(userID int, status, subscriptionID string, lastPaymentDate, nextBillingDate time.Time) error
	IsUserSubscriptionActive(userID int) (bool, error)
	GetUserFeedCount(userID int) (int, error)
	UpdateUserMaxArticlesOnFeedAdd(userID int, maxArticles int) error

	// Admin methods
	SetUserAdmin(userID int, isAdmin bool) error
	SetUserAdminAtomic(targetID, callerID int, isAdmin bool) error
	GrantFreeMonths(userID int, months int) error
	GetUserByEmail(email string) (*User, error)

	// Feed methods
	AddFeed(feed *Feed) error
	UpdateFeed(feed *Feed) error
	UpdateFeedTracking(feedID int, lastChecked, lastHadNewContent time.Time, averageUpdateInterval int) error
	GetFeeds() ([]Feed, error)
	GetFeedByURL(url string) (*Feed, error)
	GetUserFeeds(userID int) ([]Feed, error)
	GetAllUserFeeds() ([]Feed, error)
	UpdateFeedCacheHeaders(feedID int, etag, lastModified string) error
	DeleteFeed(id int) error
	SubscribeUserToFeed(userID, feedID int) error
	UnsubscribeUserFromFeed(userID, feedID int) error

	// Article methods
	AddArticle(article *Article) error
	FilterExistingArticleURLs(feedID int, urls []string) (map[string]bool, error)
	GetArticles(feedID int) ([]Article, error)
	GetUserArticles(userID int) ([]Article, error)
	GetUserArticlesPaginated(userID int, limit int, cursor string, unreadOnly bool) (*ArticlePaginationResult, error)
	GetUserFeedArticles(userID, feedID int) ([]Article, error)
	GetUserFeedArticlesPaginated(userID, feedID int, limit int, cursor string, unreadOnly bool) (*ArticlePaginationResult, error)
	// GetUserStarredArticlesPaginated and SearchUserArticlesPaginated cover
	// subscribed feeds only, newest first. A search matches titles that
	// contain every word of query, and can return a short page with a cursor.
	GetUserStarredArticlesPaginated(userID, limit int, cursor string) (*ArticlePaginationResult, error)
	SearchUserArticlesPaginated(userID int, query string, limit int, cursor string) (*ArticlePaginationResult, error)
	GetArticleByID(userID, articleID int) (*Article, error)

	// User article status methods
	GetUserArticleStatus(userID, articleID int) (*UserArticle, error)
	SetUserArticleStatus(userID, articleID int, isRead, isStarred bool) error
	BatchSetUserArticleStatus(userID int, articles []Article, isRead, isStarred bool) error
	MarkAllUserArticlesRead(userID int) (int, error)
	MarkUserArticleRead(userID, articleID int, isRead bool) error
	ToggleUserArticleStar(userID, articleID int) error
	GetUserUnreadCounts(userID int) (map[int]int, error)
	GetTotalArticleCount(userID int) (int, error)
	GetAccountStats(userID int) (map[string]interface{}, error)
	CleanupOrphanedUserArticles(olderThanDays int) (int, error)
	GetUserArticleHistoryPage(userID int, cursor string, limit int) ([]UserArticleRecord, string, error)

	// Session methods
	CreateSession(session *Session) error
	GetSession(sessionID string) (*Session, error)
	UpdateSessionExpiry(sessionID string, newExpiry time.Time) error
	DeleteSession(sessionID string) error
	DeleteExpiredSessions() error
	GetUserSessions(userID int) ([]Session, error)
	DeleteUserSessions(userID int) error

	// Account deletion methods
	DeleteUserAccount(userID int) error
	// CreateAccountTombstone writes a tombstone that expires at expiresAt,
	// or never if expiresAt is zero. It never shortens an existing
	// tombstone: a permanent one stays permanent, and otherwise the later
	// expiry wins.
	CreateAccountTombstone(id string, expiresAt time.Time) error
	// HasAccountTombstone reports whether an unexpired tombstone exists.
	HasAccountTombstone(id string) (bool, error)
	// DeleteExpiredAccountTombstones deletes tombstones that expired before
	// now and returns how many it deleted.
	DeleteExpiredAccountTombstones(now time.Time) (int, error)
	SetDeletionRequestedAt(userID int, at time.Time) error

	// Data retention methods
	RecordUserActivity(userID int, at time.Time) error
	GetUserLastSeen(userID int) (time.Time, error)
	GetUserRetentionInfo() ([]UserRetentionInfo, error)
	GetAllUserFeedSubscriptions() ([]UserFeed, error)
	ClearAuditLogIPsBefore(cutoff time.Time) (int, error)

	// Audit log methods
	CreateAuditLog(log *AuditLog) error
	GetAuditLogs(limit, offset int, filters map[string]interface{}) ([]AuditLog, error)

	UpdateFeedLastFetch(feedID int, lastFetch time.Time) error
	UpdateFeedAfterRefresh(feedID int, lastChecked, lastHadNewContent time.Time, averageUpdateInterval int, lastFetch time.Time, etag, lastModified string) error
	Close() error
}

type DB struct {
	*sql.DB
}

type User struct {
	ID                   int       `json:"id"`
	GoogleID             string    `json:"google_id"`
	Email                string    `json:"email"`
	Name                 string    `json:"name"`
	Avatar               string    `json:"avatar"`
	CreatedAt            time.Time `json:"created_at"`
	SubscriptionStatus   string    `json:"subscription_status"`            // 'trial', 'active', 'cancelled', 'expired', 'admin'
	SubscriptionID       string    `json:"subscription_id"`                // Stripe subscription ID
	TrialEndsAt          time.Time `json:"trial_ends_at"`                  // When free trial expires
	LastPaymentDate      time.Time `json:"last_payment_date"`              // Last successful payment
	NextBillingDate      time.Time `json:"next_billing_date"`              // Next billing date for active subscriptions
	IsAdmin              bool      `json:"is_admin"`                       // Admin users bypass subscription limits
	FreeMonthsRemaining  int       `json:"free_months_remaining"`          // Additional free months granted
	MaxArticlesOnFeedAdd int       `json:"max_articles_on_feed_add"`       // Max articles to import when adding a new feed (0 = unlimited)
	DeletionRequestedAt  time.Time `json:"deletion_requested_at,omitzero"` // Set when DELETE /api/account is requested; zero if none is pending
}

type Feed struct {
	ID                    int       `json:"id"`
	Title                 string    `json:"title"`
	URL                   string    `json:"url"`
	Description           string    `json:"description"`
	CreatedAt             time.Time `json:"created_at"`
	UpdatedAt             time.Time `json:"updated_at"`
	LastFetch             time.Time `json:"last_fetch"`
	LastChecked           time.Time `json:"last_checked"`            // When we last attempted to check for updates
	LastHadNewContent     time.Time `json:"last_had_new_content"`    // When we last found new articles
	AverageUpdateInterval int       `json:"average_update_interval"` // Average seconds between updates (0 = unknown)
	ETag                  string    `json:"etag"`                    // HTTP ETag for conditional requests
	LastModified          string    `json:"last_modified"`           // HTTP Last-Modified for conditional requests
}

type Article struct {
	ID          int       `json:"id"`
	FeedID      int       `json:"feed_id"`
	FeedTitle   string    `json:"feed_title,omitempty"`
	Title       string    `json:"title"`
	URL         string    `json:"url"`
	Content     string    `json:"content"`
	Description string    `json:"description"`
	Author      string    `json:"author"`
	PublishedAt time.Time `json:"published_at"`
	CreatedAt   time.Time `json:"created_at"`
	IsRead      bool      `json:"is_read"`
	IsStarred   bool      `json:"is_starred"`
}

type UserFeed struct {
	UserID int `json:"user_id"`
	FeedID int `json:"feed_id"`
}

type UserArticle struct {
	UserID    int  `json:"user_id"`
	ArticleID int  `json:"article_id"`
	IsRead    bool `json:"is_read"`
	IsStarred bool `json:"is_starred"`
}

// UserRetentionInfo summarizes one account for the data retention policy and
// the admin usage statistics.
type UserRetentionInfo struct {
	UserID              int
	SubscriptionStatus  string
	IsAdmin             bool
	FreeMonthsRemaining int
	CreatedAt           time.Time
	TrialEndsAt         time.Time
	LastSeenAt          time.Time // zero if no activity has been recorded
	DeletionRequestedAt time.Time // zero if no deletion is pending
}

// DeletedUserPseudonym replaces a deleted user's email in retained audit log
// entries.
func DeletedUserPseudonym(userID int) string {
	return fmt.Sprintf("deleted-user-%d", userID)
}

// UserArticleRecord is one entry in a user's read/starred history, joined to
// the article it refers to. The article fields are zero if the article no
// longer exists.
type UserArticleRecord struct {
	ArticleID   int       `json:"article_id"`
	FeedID      int       `json:"feed_id,omitzero"`
	Title       string    `json:"title,omitzero"`
	URL         string    `json:"url,omitzero"`
	PublishedAt time.Time `json:"published_at,omitzero"`
	IsRead      bool      `json:"is_read"`
	IsStarred   bool      `json:"is_starred"`
}

type Session struct {
	ID        string    `json:"id"`
	UserID    int       `json:"user_id"`
	CreatedAt time.Time `json:"created_at"`
	ExpiresAt time.Time `json:"expires_at"`
}

type AuditLog struct {
	ID               int       `json:"id"`
	Timestamp        time.Time `json:"timestamp"`
	AdminUserID      int       `json:"admin_user_id"`
	AdminEmail       string    `json:"admin_email"`
	OperationType    string    `json:"operation_type"`
	TargetUserID     int       `json:"target_user_id"`
	TargetUserEmail  string    `json:"target_user_email"`
	OperationDetails string    `json:"operation_details"` // JSON string
	IPAddress        string    `json:"ip_address"`
	Result           string    `json:"result"` // "success" or "failure"
	ErrorMessage     string    `json:"error_message"`
}

func InitDB() (Database, error) {
	if projectID := os.Getenv("GOOGLE_CLOUD_PROJECT"); projectID != "" {
		return NewDatastoreDB(projectID)
	}

	db, err := sql.Open("sqlite3", "./goread2.db?_loc=auto")
	if err != nil {
		return nil, err
	}

	if err := db.Ping(); err != nil {
		return nil, err
	}

	dbWrapper := &DB{db}
	if err := dbWrapper.CreateTables(); err != nil {
		return nil, err
	}

	if err := dbWrapper.migrateDatabase(); err != nil {
		return nil, err
	}

	return dbWrapper, nil
}

// CreateTables creates all necessary database tables (public for testing)
func (db *DB) CreateTables() error {
	usersTable := `
	CREATE TABLE IF NOT EXISTS users (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		google_id TEXT UNIQUE NOT NULL,
		email TEXT UNIQUE NOT NULL,
		name TEXT NOT NULL,
		avatar TEXT,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		subscription_status TEXT DEFAULT 'trial',
		subscription_id TEXT,
		trial_ends_at DATETIME,
		last_payment_date DATETIME,
		next_billing_date DATETIME,
		is_admin BOOLEAN DEFAULT 0,
		free_months_remaining INTEGER DEFAULT 0,
		max_articles_on_feed_add INTEGER DEFAULT 100,
		deletion_requested_at DATETIME
	);`

	feedsTable := `
	CREATE TABLE IF NOT EXISTS feeds (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		title TEXT NOT NULL,
		url TEXT UNIQUE NOT NULL,
		description TEXT,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		updated_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		last_fetch DATETIME DEFAULT CURRENT_TIMESTAMP,
		last_checked DATETIME DEFAULT CURRENT_TIMESTAMP,
		last_had_new_content DATETIME DEFAULT CURRENT_TIMESTAMP,
		average_update_interval INTEGER DEFAULT 0,
		etag TEXT DEFAULT '',
		last_modified TEXT DEFAULT ''
	);`

	articlesTable := `
	CREATE TABLE IF NOT EXISTS articles (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		feed_id INTEGER NOT NULL,
		title TEXT NOT NULL,
		url TEXT UNIQUE NOT NULL,
		content TEXT,
		description TEXT,
		author TEXT,
		published_at DATETIME,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		FOREIGN KEY (feed_id) REFERENCES feeds (id) ON DELETE CASCADE
	);`

	userFeedsTable := `
	CREATE TABLE IF NOT EXISTS user_feeds (
		user_id INTEGER NOT NULL,
		feed_id INTEGER NOT NULL,
		PRIMARY KEY (user_id, feed_id),
		FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE,
		FOREIGN KEY (feed_id) REFERENCES feeds (id) ON DELETE CASCADE
	);`

	userArticlesTable := `
	CREATE TABLE IF NOT EXISTS user_articles (
		user_id INTEGER NOT NULL,
		article_id INTEGER NOT NULL,
		is_read BOOLEAN DEFAULT FALSE,
		is_starred BOOLEAN DEFAULT FALSE,
		PRIMARY KEY (user_id, article_id),
		FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE,
		FOREIGN KEY (article_id) REFERENCES articles (id) ON DELETE CASCADE
	);`

	adminTokensTable := `
	CREATE TABLE IF NOT EXISTS admin_tokens (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		token_hash TEXT UNIQUE NOT NULL,
		description TEXT NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		last_used_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		is_active BOOLEAN DEFAULT 1
	);`

	sessionsTable := `
	CREATE TABLE IF NOT EXISTS sessions (
		id TEXT PRIMARY KEY,
		user_id INTEGER NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		expires_at DATETIME NOT NULL,
		FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
	);`

	auditLogsTable := `
	CREATE TABLE IF NOT EXISTS audit_logs (
		id INTEGER PRIMARY KEY AUTOINCREMENT,
		timestamp DATETIME DEFAULT CURRENT_TIMESTAMP,
		admin_user_id INTEGER,
		admin_email TEXT NOT NULL,
		operation_type TEXT NOT NULL,
		target_user_id INTEGER,
		target_user_email TEXT,
		operation_details TEXT,
		ip_address TEXT,
		result TEXT NOT NULL,
		error_message TEXT
	);`

	userActivityTable := `
	CREATE TABLE IF NOT EXISTS user_activity (
		user_id INTEGER PRIMARY KEY,
		last_seen_at DATETIME NOT NULL
	);`

	accountTombstonesTable := `
	CREATE TABLE IF NOT EXISTS account_tombstones (
		id TEXT PRIMARY KEY,
		deleted_at DATETIME NOT NULL,
		expires_at DATETIME
	);`

	tables := []string{usersTable, feedsTable, articlesTable, userFeedsTable, userArticlesTable, adminTokensTable, sessionsTable, auditLogsTable, accountTombstonesTable, userActivityTable}

	for _, table := range tables {
		if _, err := db.Exec(table); err != nil {
			return err
		}
	}

	// Create performance indexes
	if err := db.CreateIndexes(); err != nil {
		return err
	}

	return nil
}

// CreateIndexes creates all database indexes (public for testing)
func (db *DB) CreateIndexes() error {
	indexes := []string{
		// Articles table indexes for better query performance
		`CREATE INDEX IF NOT EXISTS idx_articles_feed_id ON articles (feed_id)`,
		`CREATE INDEX IF NOT EXISTS idx_articles_published_at ON articles (published_at DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_articles_feed_published ON articles (feed_id, published_at DESC)`,

		// User articles table indexes for read status queries
		`CREATE INDEX IF NOT EXISTS idx_user_articles_user_id ON user_articles (user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_user_articles_article_id ON user_articles (article_id)`,
		`CREATE INDEX IF NOT EXISTS idx_user_articles_read ON user_articles (user_id, is_read)`,
		// Critical index for unread count queries - optimizes EXISTS subquery
		`CREATE INDEX IF NOT EXISTS idx_user_articles_article_user_read ON user_articles (article_id, user_id, is_read)`,

		// User feeds table index for subscription lookups
		`CREATE INDEX IF NOT EXISTS idx_user_feeds_user_id ON user_feeds (user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_user_feeds_feed_id ON user_feeds (feed_id)`,

		// Users table indexes for authentication
		`CREATE INDEX IF NOT EXISTS idx_users_google_id ON users (google_id)`,
		`CREATE INDEX IF NOT EXISTS idx_users_email ON users (email)`,

		// Admin tokens table indexes for authentication
		`CREATE INDEX IF NOT EXISTS idx_admin_tokens_hash ON admin_tokens (token_hash)`,
		`CREATE INDEX IF NOT EXISTS idx_admin_tokens_active ON admin_tokens (is_active)`,

		// Audit logs table indexes for querying
		`CREATE INDEX IF NOT EXISTS idx_audit_logs_timestamp ON audit_logs (timestamp DESC)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_logs_admin_user ON audit_logs (admin_user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_logs_target_user ON audit_logs (target_user_id)`,
		`CREATE INDEX IF NOT EXISTS idx_audit_logs_operation ON audit_logs (operation_type)`,
	}

	for _, index := range indexes {
		if _, err := db.Exec(index); err != nil {
			return fmt.Errorf("failed to create index: %w", err)
		}
	}

	return nil
}

func (db *DB) migrateDatabase() error {
	// Add missing columns to existing users table if they don't exist
	userColumns := []string{
		"ALTER TABLE users ADD COLUMN google_id TEXT",
		"ALTER TABLE users ADD COLUMN email TEXT",
		"ALTER TABLE users ADD COLUMN name TEXT",
		"ALTER TABLE users ADD COLUMN avatar TEXT",
		"ALTER TABLE users ADD COLUMN subscription_status TEXT DEFAULT 'trial'",
		"ALTER TABLE users ADD COLUMN subscription_id TEXT",
		"ALTER TABLE users ADD COLUMN trial_ends_at DATETIME",
		"ALTER TABLE users ADD COLUMN last_payment_date DATETIME",
		"ALTER TABLE users ADD COLUMN next_billing_date DATETIME",
		"ALTER TABLE users ADD COLUMN is_admin BOOLEAN DEFAULT 0",
		"ALTER TABLE users ADD COLUMN free_months_remaining INTEGER DEFAULT 0",
		"ALTER TABLE users ADD COLUMN max_articles_on_feed_add INTEGER DEFAULT 100",
		"ALTER TABLE users ADD COLUMN deletion_requested_at DATETIME",
		"ALTER TABLE account_tombstones ADD COLUMN expires_at DATETIME",
	}

	for _, alterQuery := range userColumns {
		_, err := db.Exec(alterQuery)
		if err != nil {
			// Ignore "duplicate column" errors - column already exists
			if !strings.Contains(err.Error(), "duplicate column name") {
				return fmt.Errorf("migration failed: %w", err)
			}
		}
	}

	// Add missing columns to existing feeds table for smart update tracking
	// Note: SQLite doesn't allow CURRENT_TIMESTAMP as default in ALTER TABLE
	// So we add columns with NULL default, then update existing rows
	feedColumns := []string{
		"ALTER TABLE feeds ADD COLUMN last_checked DATETIME",
		"ALTER TABLE feeds ADD COLUMN last_had_new_content DATETIME",
		"ALTER TABLE feeds ADD COLUMN average_update_interval INTEGER DEFAULT 0",
	}

	for _, alterQuery := range feedColumns {
		_, err := db.Exec(alterQuery)
		if err != nil {
			// Ignore "duplicate column" errors - column already exists
			if !strings.Contains(err.Error(), "duplicate column name") {
				return fmt.Errorf("migration failed: %w", err)
			}
		}
	}

	// Add ETag and LastModified columns for HTTP conditional requests
	cacheColumns := []string{
		"ALTER TABLE feeds ADD COLUMN etag TEXT DEFAULT ''",
		"ALTER TABLE feeds ADD COLUMN last_modified TEXT DEFAULT ''",
	}

	for _, alterQuery := range cacheColumns {
		_, err := db.Exec(alterQuery)
		if err != nil {
			if !strings.Contains(err.Error(), "duplicate column name") {
				return fmt.Errorf("migration failed: %w", err)
			}
		}
	}

	// Update existing feeds to have current timestamp for new tracking fields
	// This only affects feeds that existed before the migration
	_, errUpdate := db.Exec(`
		UPDATE feeds
		SET last_checked = COALESCE(last_checked, last_fetch),
		    last_had_new_content = COALESCE(last_had_new_content, last_fetch)
		WHERE last_checked IS NULL OR last_had_new_content IS NULL
	`)
	if errUpdate != nil {
		log.Printf("Warning: Failed to set initial tracking timestamps: %v", errUpdate)
	}

	// Set trial_ends_at for existing users who don't have it set
	updateTrialQuery := `
		UPDATE users
		SET trial_ends_at = datetime(created_at, '+30 days')
		WHERE trial_ends_at IS NULL AND subscription_status = 'trial'
	`
	_, err := db.Exec(updateTrialQuery)
	if err != nil {
		return fmt.Errorf("failed to set trial end dates: %w", err)
	}

	// Create sessions table if it doesn't exist
	sessionsTable := `
	CREATE TABLE IF NOT EXISTS sessions (
		id TEXT PRIMARY KEY,
		user_id INTEGER NOT NULL,
		created_at DATETIME DEFAULT CURRENT_TIMESTAMP,
		expires_at DATETIME NOT NULL,
		FOREIGN KEY (user_id) REFERENCES users (id) ON DELETE CASCADE
	);`
	_, err = db.Exec(sessionsTable)
	if err != nil {
		return fmt.Errorf("failed to create sessions table: %w", err)
	}

	// Ensure indexes are created on existing databases
	if err := db.CreateIndexes(); err != nil {
		return err
	}

	return nil
}

func (db *DB) Close() error {
	return db.DB.Close()
}

func (db *DB) AddFeed(feed *Feed) error {
	query := `INSERT INTO feeds (title, url, description, created_at, updated_at, last_fetch, last_checked, last_had_new_content, average_update_interval, etag, last_modified)
			  VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	result, err := db.Exec(query, feed.Title, feed.URL, feed.Description,
		feed.CreatedAt, feed.UpdatedAt, feed.LastFetch, feed.LastChecked, feed.LastHadNewContent, feed.AverageUpdateInterval,
		feed.ETag, feed.LastModified)
	if err != nil {
		return err
	}

	id, err := result.LastInsertId()
	if err != nil {
		return err
	}
	feed.ID = int(id)
	return nil
}

func (db *DB) UpdateFeed(feed *Feed) error {
	query := `UPDATE feeds SET title = ?, description = ?, updated_at = ? WHERE id = ?`
	_, err := db.Exec(query, feed.Title, feed.Description, time.Now(), feed.ID)
	return err
}

func (db *DB) UpdateFeedTracking(feedID int, lastChecked, lastHadNewContent time.Time, averageUpdateInterval int) error {
	query := `UPDATE feeds SET last_checked = ?, last_had_new_content = ?, average_update_interval = ? WHERE id = ?`
	_, err := db.Exec(query, lastChecked, lastHadNewContent, averageUpdateInterval, feedID)
	return err
}

func (db *DB) UpdateFeedCacheHeaders(feedID int, etag, lastModified string) error {
	query := `UPDATE feeds SET etag = ?, last_modified = ? WHERE id = ?`
	_, err := db.Exec(query, etag, lastModified, feedID)
	return err
}

func (db *DB) GetFeeds() ([]Feed, error) {
	query := `SELECT id, title, url, description, created_at, updated_at, last_fetch,
			  last_checked, last_had_new_content, average_update_interval,
			  COALESCE(etag, ''), COALESCE(last_modified, '')
			  FROM feeds ORDER BY title`
	rows, err := db.Query(query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var feeds []Feed
	for rows.Next() {
		var feed Feed
		err := rows.Scan(&feed.ID, &feed.Title, &feed.URL, &feed.Description,
			&feed.CreatedAt, &feed.UpdatedAt, &feed.LastFetch, &feed.LastChecked, &feed.LastHadNewContent, &feed.AverageUpdateInterval,
			&feed.ETag, &feed.LastModified)
		if err != nil {
			return nil, err
		}
		feeds = append(feeds, feed)
	}

	return feeds, nil
}

func (db *DB) GetFeedByURL(url string) (*Feed, error) {
	query := `SELECT id, title, url, description, created_at, updated_at, last_fetch,
			  last_checked, last_had_new_content, average_update_interval,
			  COALESCE(etag, ''), COALESCE(last_modified, '')
			  FROM feeds WHERE url = ?`
	var feed Feed
	err := db.QueryRow(query, url).Scan(&feed.ID, &feed.Title, &feed.URL, &feed.Description,
		&feed.CreatedAt, &feed.UpdatedAt, &feed.LastFetch, &feed.LastChecked, &feed.LastHadNewContent, &feed.AverageUpdateInterval,
		&feed.ETag, &feed.LastModified)
	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &feed, nil
}

func (db *DB) DeleteFeed(id int) error {
	query := `DELETE FROM feeds WHERE id = ?`
	_, err := db.Exec(query, id)
	return err
}

func (db *DB) AddArticle(article *Article) error {
	// ON CONFLICT DO UPDATE ensures last_insert_rowid() returns the existing row's ID
	// for duplicate URLs, making the ID assignment atomic (no separate SELECT needed).
	query := `INSERT INTO articles
			  (feed_id, title, url, content, description, author, published_at, created_at)
			  VALUES (?, ?, ?, ?, ?, ?, ?, ?)
			  ON CONFLICT(url) DO UPDATE SET id=id`

	result, err := db.Exec(query, article.FeedID, article.Title, article.URL, article.Content,
		article.Description, article.Author, article.PublishedAt, article.CreatedAt)
	if err != nil {
		return err
	}

	id, err := result.LastInsertId()
	if err != nil {
		return err
	}
	article.ID = int(id)
	return nil
}

func (db *DB) GetArticles(feedID int) ([]Article, error) {
	query := `SELECT id, feed_id, title, url, content, description, author, 
			  published_at, created_at 
			  FROM articles WHERE feed_id = ? ORDER BY published_at DESC`

	rows, err := db.Query(query, feedID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var articles []Article
	for rows.Next() {
		var article Article
		err := rows.Scan(&article.ID, &article.FeedID, &article.Title, &article.URL,
			&article.Content, &article.Description, &article.Author,
			&article.PublishedAt, &article.CreatedAt)
		if err != nil {
			return nil, err
		}
		// Default read/starred status to false for this basic method
		article.IsRead = false
		article.IsStarred = false
		articles = append(articles, article)
	}

	return articles, nil
}

// Legacy single-user methods - deprecated in favor of multi-user methods
// func (db *DB) MarkRead(articleID int, isRead bool) error {
// 	// This method is deprecated - use MarkUserArticleRead instead
// 	return fmt.Errorf("deprecated: use MarkUserArticleRead instead")
// }

// func (db *DB) ToggleStar(articleID int) error {
// 	// This method is deprecated - use ToggleUserArticleStar instead
// 	return fmt.Errorf("deprecated: use ToggleUserArticleStar instead")
// }

func (db *DB) UpdateFeedLastFetch(feedID int, lastFetch time.Time) error {
	query := `UPDATE feeds SET last_fetch = ? WHERE id = ?`
	_, err := db.Exec(query, lastFetch, feedID)
	return err
}

func (db *DB) FilterExistingArticleURLs(feedID int, urls []string) (map[string]bool, error) {
	if len(urls) == 0 {
		return map[string]bool{}, nil
	}
	placeholders := make([]string, len(urls))
	args := make([]interface{}, 0, len(urls)+1)
	args = append(args, feedID)
	for i, url := range urls {
		placeholders[i] = "?"
		args = append(args, url)
	}
	query := fmt.Sprintf(`SELECT url FROM articles WHERE feed_id = ? AND url IN (%s)`,
		strings.Join(placeholders, ","))
	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	existing := make(map[string]bool)
	for rows.Next() {
		var u string
		if err := rows.Scan(&u); err != nil {
			return nil, err
		}
		existing[u] = true
	}
	return existing, rows.Err()
}

func (db *DB) UpdateFeedAfterRefresh(feedID int, lastChecked, lastHadNewContent time.Time, averageUpdateInterval int, lastFetch time.Time, etag, lastModified string) error {
	query := `UPDATE feeds SET last_checked = ?, last_had_new_content = ?, average_update_interval = ?, last_fetch = ?, etag = ?, last_modified = ? WHERE id = ?`
	_, err := db.Exec(query, lastChecked, lastHadNewContent, averageUpdateInterval, lastFetch, etag, lastModified, feedID)
	return err
}

// User methods
func (db *DB) CreateUser(user *User) error {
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

	query := `INSERT INTO users (google_id, email, name, avatar, created_at, subscription_status, subscription_id, trial_ends_at, last_payment_date, next_billing_date, max_articles_on_feed_add)
			  VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	result, err := db.Exec(query, user.GoogleID, user.Email, user.Name, user.Avatar, user.CreatedAt,
		user.SubscriptionStatus, user.SubscriptionID, user.TrialEndsAt, user.LastPaymentDate, user.NextBillingDate, user.MaxArticlesOnFeedAdd)
	if err != nil {
		var sqliteErr sqlite3.Error
		if errors.As(err, &sqliteErr) && sqliteErr.ExtendedCode == sqlite3.ErrConstraintUnique {
			return fmt.Errorf("%w: %w", ErrGoogleIDTaken, err)
		}
		return err
	}

	id, err := result.LastInsertId()
	if err != nil {
		return err
	}
	user.ID = int(id)
	return nil
}

func (db *DB) GetUserByGoogleID(googleID string) (*User, error) {
	query := `SELECT id, google_id, email, name, avatar, created_at,
			  COALESCE(subscription_status, 'trial') as subscription_status,
			  COALESCE(subscription_id, '') as subscription_id,
			  trial_ends_at, last_payment_date, next_billing_date,
			  COALESCE(is_admin, 0) as is_admin,
			  COALESCE(free_months_remaining, 0) as free_months_remaining,
			  COALESCE(max_articles_on_feed_add, 100) as max_articles_on_feed_add,
			  deletion_requested_at
			  FROM users WHERE google_id = ?`

	var user User
	var trialEndsAt sql.NullTime
	var lastPaymentDate sql.NullTime
	var nextBillingDate sql.NullTime
	var deletionRequestedAt sql.NullTime

	err := db.QueryRow(query, googleID).Scan(&user.ID, &user.GoogleID, &user.Email,
		&user.Name, &user.Avatar, &user.CreatedAt, &user.SubscriptionStatus,
		&user.SubscriptionID, &trialEndsAt, &lastPaymentDate, &nextBillingDate,
		&user.IsAdmin, &user.FreeMonthsRemaining, &user.MaxArticlesOnFeedAdd, &deletionRequestedAt)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("%w: %w", ErrUserNotFound, err)
	}
	if err != nil {
		return nil, err
	}

	// Handle nullable datetime fields
	if trialEndsAt.Valid {
		user.TrialEndsAt = trialEndsAt.Time
	} else {
		// Set default trial end date if not set
		user.TrialEndsAt = user.CreatedAt.AddDate(0, 0, 30)
	}

	if lastPaymentDate.Valid {
		user.LastPaymentDate = lastPaymentDate.Time
	}

	if nextBillingDate.Valid {
		user.NextBillingDate = nextBillingDate.Time
	}

	if deletionRequestedAt.Valid {
		user.DeletionRequestedAt = deletionRequestedAt.Time
	}

	return &user, nil
}

func (db *DB) GetUserByID(userID int) (*User, error) {
	query := `SELECT id, google_id, email, name, avatar, created_at,
			  COALESCE(subscription_status, 'trial') as subscription_status,
			  COALESCE(subscription_id, '') as subscription_id,
			  trial_ends_at, last_payment_date, next_billing_date,
			  COALESCE(is_admin, 0) as is_admin,
			  COALESCE(free_months_remaining, 0) as free_months_remaining,
			  COALESCE(max_articles_on_feed_add, 100) as max_articles_on_feed_add,
			  deletion_requested_at
			  FROM users WHERE id = ?`

	var user User
	var trialEndsAt sql.NullTime
	var lastPaymentDate sql.NullTime
	var nextBillingDate sql.NullTime
	var deletionRequestedAt sql.NullTime

	err := db.QueryRow(query, userID).Scan(&user.ID, &user.GoogleID, &user.Email,
		&user.Name, &user.Avatar, &user.CreatedAt, &user.SubscriptionStatus,
		&user.SubscriptionID, &trialEndsAt, &lastPaymentDate, &nextBillingDate,
		&user.IsAdmin, &user.FreeMonthsRemaining, &user.MaxArticlesOnFeedAdd, &deletionRequestedAt)
	if err == sql.ErrNoRows {
		return nil, fmt.Errorf("%w: %w", ErrUserNotFound, err)
	}
	if err != nil {
		return nil, err
	}

	// Handle nullable datetime fields
	if trialEndsAt.Valid {
		user.TrialEndsAt = trialEndsAt.Time
	} else {
		// Set default trial end date if not set
		user.TrialEndsAt = user.CreatedAt.AddDate(0, 0, 30)
	}

	if lastPaymentDate.Valid {
		user.LastPaymentDate = lastPaymentDate.Time
	}

	if nextBillingDate.Valid {
		user.NextBillingDate = nextBillingDate.Time
	}

	if deletionRequestedAt.Valid {
		user.DeletionRequestedAt = deletionRequestedAt.Time
	}

	return &user, nil
}

// User feed methods
func (db *DB) GetUserFeeds(userID int) ([]Feed, error) {
	query := `SELECT f.id, f.title, f.url, f.description, f.created_at, f.updated_at, f.last_fetch,
			  f.last_checked, f.last_had_new_content, f.average_update_interval,
			  COALESCE(f.etag, ''), COALESCE(f.last_modified, '')
			  FROM feeds f
			  JOIN user_feeds uf ON f.id = uf.feed_id
			  WHERE uf.user_id = ?
			  ORDER BY f.title`

	rows, err := db.Query(query, userID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var feeds []Feed
	for rows.Next() {
		var feed Feed
		err := rows.Scan(&feed.ID, &feed.Title, &feed.URL, &feed.Description,
			&feed.CreatedAt, &feed.UpdatedAt, &feed.LastFetch, &feed.LastChecked, &feed.LastHadNewContent, &feed.AverageUpdateInterval,
			&feed.ETag, &feed.LastModified)
		if err != nil {
			return nil, err
		}
		feeds = append(feeds, feed)
	}

	return feeds, nil
}

func (db *DB) GetAllUserFeeds() ([]Feed, error) {
	query := `SELECT DISTINCT f.id, f.title, f.url, f.description, f.created_at, f.updated_at, f.last_fetch,
			  f.last_checked, f.last_had_new_content, f.average_update_interval,
			  COALESCE(f.etag, ''), COALESCE(f.last_modified, '')
			  FROM feeds f
			  JOIN user_feeds uf ON f.id = uf.feed_id
			  ORDER BY f.title`

	rows, err := db.Query(query)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var feeds []Feed
	for rows.Next() {
		var feed Feed
		err := rows.Scan(&feed.ID, &feed.Title, &feed.URL, &feed.Description,
			&feed.CreatedAt, &feed.UpdatedAt, &feed.LastFetch, &feed.LastChecked, &feed.LastHadNewContent, &feed.AverageUpdateInterval,
			&feed.ETag, &feed.LastModified)
		if err != nil {
			return nil, err
		}
		feeds = append(feeds, feed)
	}

	return feeds, nil
}

func (db *DB) SubscribeUserToFeed(userID, feedID int) error {
	query := `INSERT OR IGNORE INTO user_feeds (user_id, feed_id) VALUES (?, ?)`
	_, err := db.Exec(query, userID, feedID)
	return err
}

func (db *DB) UnsubscribeUserFromFeed(userID, feedID int) error {
	// Remove the user-feed subscription
	// Note: Orphaned user_articles will be cleaned up by periodic background job
	// (see CleanupOrphanedUserArticles)
	query := `DELETE FROM user_feeds WHERE user_id = ? AND feed_id = ?`
	_, err := db.Exec(query, userID, feedID)
	return err
}

// User article methods
func (db *DB) GetUserArticles(userID int) ([]Article, error) {
	result, err := db.GetUserArticlesPaginated(userID, 50, "", false) // Default: first 50 articles
	if err != nil {
		return nil, err
	}
	return result.Articles, nil
}

// articleFilter narrows an article list. The zero value lists everything in
// the user's feeds.
type articleFilter struct {
	feedID      int
	unreadOnly  bool
	starredOnly bool
	// matchTitle, if set, keeps only articles whose title it accepts.
	matchTitle func(title string) bool
}

func (db *DB) GetUserStarredArticlesPaginated(userID, limit int, cursor string) (*ArticlePaginationResult, error) {
	return db.getUserArticlesPaginated(userID, articleFilter{starredOnly: true}, limit, cursor)
}

func (db *DB) SearchUserArticlesPaginated(userID int, query string, limit int, cursor string) (*ArticlePaginationResult, error) {
	return db.getUserArticlesPaginated(userID, articleFilter{matchTitle: titleMatcher(query)}, limit, cursor)
}

// GetUserArticlesPaginated fetches user articles with cursor-based pagination
// Uses keyset pagination for efficient querying without scanning skipped rows
func (db *DB) GetUserArticlesPaginated(userID int, limit int, cursor string, unreadOnly bool) (*ArticlePaginationResult, error) {
	return db.getUserArticlesPaginated(userID, articleFilter{unreadOnly: unreadOnly}, limit, cursor)
}

// GetUserFeedArticlesPaginated fetches a single feed's articles with the same cursor-based
// pagination as GetUserArticlesPaginated. Returns an empty result if the user isn't
// subscribed to feedID, since the underlying query requires a user_feeds match.
func (db *DB) GetUserFeedArticlesPaginated(userID, feedID int, limit int, cursor string, unreadOnly bool) (*ArticlePaginationResult, error) {
	return db.getUserArticlesPaginated(userID, articleFilter{feedID: feedID, unreadOnly: unreadOnly}, limit, cursor)
}

// getUserArticlesPaginated backs both GetUserArticlesPaginated and GetUserFeedArticlesPaginated.
// feedID of 0 means "all of the user's feeds"; a nonzero feedID restricts to that one feed.
func (db *DB) getUserArticlesPaginated(userID int, filter articleFilter, limit int, cursor string) (*ArticlePaginationResult, error) {
	baseQuery := `SELECT a.id, a.feed_id, f.title as feed_title, a.title, a.url, a.description, a.author,
			  a.published_at, a.created_at,
			  COALESCE(ua.is_read, 0) as is_read,
			  COALESCE(ua.is_starred, 0) as is_starred
			  FROM articles a
			  JOIN user_feeds uf ON a.feed_id = uf.feed_id
			  JOIN feeds f ON a.feed_id = f.id
			  LEFT JOIN user_articles ua ON a.id = ua.article_id AND ua.user_id = ?
			  WHERE uf.user_id = ?`

	args := []interface{}{userID, userID}

	if filter.feedID != 0 {
		baseQuery += ` AND a.feed_id = ?`
		args = append(args, filter.feedID)
	}

	// Add unread filter if requested
	if filter.unreadOnly {
		baseQuery += ` AND COALESCE(ua.is_read, 0) = 0`
	}

	if filter.starredOnly {
		baseQuery += ` AND ua.is_starred = 1`
	}

	// Apply keyset pagination if cursor is provided
	if cursor != "" {
		// Decode cursor to get last article's published_at and id
		cursorData, err := decodeSQLiteCursor(cursor)
		if err != nil {
			return nil, fmt.Errorf("invalid cursor: %w", err)
		}
		// Keyset pagination: use WHERE clause instead of OFFSET
		// Order by published_at DESC, id DESC for deterministic ordering
		baseQuery += ` AND (a.published_at < ? OR (a.published_at = ? AND a.id < ?))`
		args = append(args, cursorData.PublishedAt, cursorData.PublishedAt, cursorData.ID)
	}

	// Fetch one extra row to detect whether more results exist
	baseQuery += ` ORDER BY a.published_at DESC, a.id DESC`
	if filter.matchTitle == nil {
		baseQuery += ` LIMIT ?`
		args = append(args, limit+paginationOverfetch)
	}

	rows, err := db.Query(baseQuery, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	articles := []Article{}
	for len(articles) < limit+paginationOverfetch && rows.Next() {
		var article Article
		err := rows.Scan(&article.ID, &article.FeedID, &article.FeedTitle, &article.Title, &article.URL,
			&article.Description, &article.Author,
			&article.PublishedAt, &article.CreatedAt, &article.IsRead, &article.IsStarred)
		if err != nil {
			return nil, err
		}
		if filter.matchTitle != nil && !filter.matchTitle(article.Title) {
			continue
		}
		articles = append(articles, article)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	// Determine if there are more results and generate next cursor
	var nextCursor string
	if len(articles) > limit {
		// More results exist, create cursor from the last article we're returning
		lastArticle := articles[limit-1]
		nextCursor = encodeSQLiteCursor(lastArticle.ID, lastArticle.PublishedAt)
		articles = articles[:limit] // Trim to requested limit
	}

	return &ArticlePaginationResult{
		Articles:   articles,
		NextCursor: nextCursor,
	}, nil
}

// sqliteCursor represents the keyset values for pagination
type sqliteCursor struct {
	PublishedAt time.Time
	ID          int
}

// encodeSQLiteCursor creates a cursor from article ID and published date
func encodeSQLiteCursor(id int, publishedAt time.Time) string {
	// Format: unixnano_id to preserve full timestamp precision
	cursorStr := fmt.Sprintf("%d_%d", publishedAt.UnixNano(), id)
	return cursorStr
}

// decodeSQLiteCursor decodes a cursor string back to cursor data
func decodeSQLiteCursor(cursor string) (*sqliteCursor, error) {
	var timestampNano int64
	var id int
	_, err := fmt.Sscanf(cursor, "%d_%d", &timestampNano, &id)
	if err != nil {
		return nil, err
	}
	return &sqliteCursor{
		PublishedAt: time.Unix(0, timestampNano),
		ID:          id,
	}, nil
}

func (db *DB) GetUserFeedArticles(userID, feedID int) ([]Article, error) {
	// First verify user is subscribed to this feed
	var subscriptionExists bool
	checkQuery := `SELECT EXISTS(SELECT 1 FROM user_feeds WHERE user_id = ? AND feed_id = ?)`
	err := db.QueryRow(checkQuery, userID, feedID).Scan(&subscriptionExists)
	if err != nil {
		return nil, fmt.Errorf("failed to check user subscription: %w", err)
	}

	if !subscriptionExists {
		// User is not subscribed to this feed
		return []Article{}, nil
	}

	query := `SELECT a.id, a.feed_id, f.title as feed_title, a.title, a.url, a.description, a.author,
			  a.published_at, a.created_at,
			  COALESCE(ua.is_read, 0) as is_read,
			  COALESCE(ua.is_starred, 0) as is_starred
			  FROM articles a
			  JOIN feeds f ON a.feed_id = f.id
			  LEFT JOIN user_articles ua ON a.id = ua.article_id AND ua.user_id = ?
			  WHERE a.feed_id = ?
			  ORDER BY a.published_at DESC`

	rows, err := db.Query(query, userID, feedID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var articles []Article
	for rows.Next() {
		var article Article
		err := rows.Scan(&article.ID, &article.FeedID, &article.FeedTitle, &article.Title, &article.URL,
			&article.Description, &article.Author,
			&article.PublishedAt, &article.CreatedAt, &article.IsRead, &article.IsStarred)
		if err != nil {
			return nil, err
		}
		articles = append(articles, article)
	}

	return articles, nil
}

func (db *DB) GetArticleByID(userID, articleID int) (*Article, error) {
	query := `SELECT a.id, a.feed_id, f.title as feed_title, a.title, a.url, a.content, a.description, a.author,
			  a.published_at, a.created_at,
			  COALESCE(ua.is_read, 0) as is_read,
			  COALESCE(ua.is_starred, 0) as is_starred
			  FROM articles a
			  JOIN feeds f ON a.feed_id = f.id
			  JOIN user_feeds uf ON a.feed_id = uf.feed_id AND uf.user_id = ?
			  LEFT JOIN user_articles ua ON a.id = ua.article_id AND ua.user_id = ?
			  WHERE a.id = ?`

	var article Article
	err := db.QueryRow(query, userID, userID, articleID).Scan(
		&article.ID, &article.FeedID, &article.FeedTitle, &article.Title, &article.URL,
		&article.Content, &article.Description, &article.Author,
		&article.PublishedAt, &article.CreatedAt, &article.IsRead, &article.IsStarred)
	if err != nil {
		if err == sql.ErrNoRows {
			return nil, nil
		}
		return nil, err
	}
	return &article, nil
}

// User article status methods
func (db *DB) GetUserArticleStatus(userID, articleID int) (*UserArticle, error) {
	query := `SELECT user_id, article_id, is_read, is_starred FROM user_articles 
			  WHERE user_id = ? AND article_id = ?`

	var userArticle UserArticle
	err := db.QueryRow(query, userID, articleID).Scan(&userArticle.UserID, &userArticle.ArticleID,
		&userArticle.IsRead, &userArticle.IsStarred)
	if err != nil {
		return nil, err
	}
	return &userArticle, nil
}

func (db *DB) SetUserArticleStatus(userID, articleID int, isRead, isStarred bool) error {
	query := `INSERT OR REPLACE INTO user_articles (user_id, article_id, is_read, is_starred) 
			  VALUES (?, ?, ?, ?)`
	_, err := db.Exec(query, userID, articleID, isRead, isStarred)
	return err
}

// isUserSubscribedToArticle reports whether userID is subscribed to the feed
// that articleID belongs to, so per-user article mutations can't be applied
// to articles from feeds the user never subscribed to.
func (db *DB) isUserSubscribedToArticle(userID, articleID int) (bool, error) {
	var dummy int
	query := `SELECT 1 FROM articles a JOIN user_feeds uf ON a.feed_id = uf.feed_id
			  WHERE a.id = ? AND uf.user_id = ?`
	err := db.QueryRow(query, articleID, userID).Scan(&dummy)
	switch err {
	case nil:
		return true, nil
	case sql.ErrNoRows:
		return false, nil
	default:
		return false, err
	}
}

func (db *DB) MarkUserArticleRead(userID, articleID int, isRead bool) error {
	if ok, err := db.isUserSubscribedToArticle(userID, articleID); err != nil {
		return err
	} else if !ok {
		return ErrArticleAccessDenied
	}

	// First check if record exists
	var dummy int
	checkQuery := `SELECT 1 FROM user_articles WHERE user_id = ? AND article_id = ?`
	err := db.QueryRow(checkQuery, userID, articleID).Scan(&dummy)

	switch err {
	case sql.ErrNoRows:
		// Create new record
		query := `INSERT INTO user_articles (user_id, article_id, is_read, is_starred) 
				  VALUES (?, ?, ?, 0)`
		_, err = db.Exec(query, userID, articleID, isRead)
	case nil:
		// Update existing record
		query := `UPDATE user_articles SET is_read = ? WHERE user_id = ? AND article_id = ?`
		_, err = db.Exec(query, isRead, userID, articleID)
	}

	return err
}

func (db *DB) ToggleUserArticleStar(userID, articleID int) error {
	if ok, err := db.isUserSubscribedToArticle(userID, articleID); err != nil {
		return err
	} else if !ok {
		return ErrArticleAccessDenied
	}

	// First check if record exists
	var currentStarred bool
	checkQuery := `SELECT is_starred FROM user_articles WHERE user_id = ? AND article_id = ?`
	err := db.QueryRow(checkQuery, userID, articleID).Scan(&currentStarred)

	switch err {
	case sql.ErrNoRows:
		// Create new record with starred = true
		query := `INSERT INTO user_articles (user_id, article_id, is_read, is_starred) 
				  VALUES (?, ?, 0, 1)`
		_, err = db.Exec(query, userID, articleID)
	case nil:
		// Update existing record
		query := `UPDATE user_articles SET is_starred = ? WHERE user_id = ? AND article_id = ?`
		_, err = db.Exec(query, !currentStarred, userID, articleID)
	}

	return err
}

func (db *DB) BatchSetUserArticleStatus(userID int, articles []Article, isRead, isStarred bool) error {
	if len(articles) == 0 {
		return nil
	}

	// Use INSERT OR REPLACE for batch operation
	query := `INSERT OR REPLACE INTO user_articles (user_id, article_id, is_read, is_starred) VALUES `

	// Build values string
	values := make([]string, len(articles))
	args := make([]interface{}, len(articles)*4)

	for i, article := range articles {
		values[i] = "(?, ?, ?, ?)"
		baseIdx := i * 4
		args[baseIdx] = userID
		args[baseIdx+1] = article.ID
		args[baseIdx+2] = isRead
		args[baseIdx+3] = isStarred
	}

	query += strings.Join(values, ", ")

	_, err := db.Exec(query, args...)
	return err
}

func (db *DB) MarkAllUserArticlesRead(userID int) (int, error) {
	result, err := db.Exec(`
		INSERT INTO user_articles (user_id, article_id, is_read, is_starred)
		SELECT ?, a.id, 1, 0
		FROM articles a
		JOIN user_feeds uf ON a.feed_id = uf.feed_id
		WHERE uf.user_id = ?
		ON CONFLICT (user_id, article_id) DO UPDATE SET is_read = 1`, userID, userID)
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	return int(n), err
}

func (db *DB) GetUserUnreadCounts(userID int) (map[int]int, error) {
	// First get user's feeds
	userFeeds, err := db.GetUserFeeds(userID)
	if err != nil {
		return nil, err
	}

	if len(userFeeds) == 0 {
		return make(map[int]int), nil
	}

	unreadCounts := make(map[int]int)

	// Process each feed individually for better performance with indexes
	for _, feed := range userFeeds {
		count, err := db.getFeedUnreadCountForUser(userID, feed.ID)
		if err != nil {
			return nil, err
		}
		unreadCounts[feed.ID] = count
	}

	return unreadCounts, nil
}

func (db *DB) GetTotalArticleCount(userID int) (int, error) {
	query := `
		SELECT COUNT(DISTINCT a.id)
		FROM articles a
		INNER JOIN user_feeds uf ON a.feed_id = uf.feed_id
		WHERE uf.user_id = ?
	`
	var count int
	err := db.QueryRow(query, userID).Scan(&count)
	return count, err
}

// GetAccountStats retrieves user account statistics in a single batched query
// Returns total articles, total unread, and active feeds count
func (db *DB) GetAccountStats(userID int) (map[string]interface{}, error) {
	// Single query to get all stats at once - avoids N+1 problem.
	// Unread/active counts are limited to the last 90 days to match getFeedUnreadCountForUser.
	query := `
		SELECT
			COUNT(DISTINCT a.id) as total_articles,
			COUNT(DISTINCT CASE
				WHEN a.published_at >= datetime('now', '-90 days')
				AND NOT EXISTS (
					SELECT 1 FROM user_articles ua
					WHERE ua.article_id = a.id
					AND ua.user_id = ?
					AND ua.is_read = 1
				) THEN a.id
			END) as total_unread,
			COUNT(DISTINCT CASE
				WHEN a.published_at >= datetime('now', '-90 days')
				AND NOT EXISTS (
					SELECT 1 FROM user_articles ua
					WHERE ua.article_id = a.id
					AND ua.user_id = ?
					AND ua.is_read = 1
				) THEN a.feed_id
			END) as active_feeds
		FROM articles a
		INNER JOIN feeds f ON a.feed_id = f.id
		INNER JOIN user_feeds uf ON f.id = uf.feed_id
		WHERE uf.user_id = ?
	`

	var totalArticles, totalUnread, activeFeeds int
	err := db.QueryRow(query, userID, userID, userID).Scan(&totalArticles, &totalUnread, &activeFeeds)
	if err != nil {
		return nil, err
	}

	stats := map[string]interface{}{
		"total_articles": totalArticles,
		"total_unread":   totalUnread,
		"active_feeds":   activeFeeds,
	}

	return stats, nil
}

// Helper function to get unread count for a specific feed efficiently.
// Only considers articles published within the last 90 days to cap read costs.
func (db *DB) getFeedUnreadCountForUser(userID, feedID int) (int, error) {
	// Count recent articles in feed that are NOT marked as read by user
	query := `
		SELECT COUNT(*)
		FROM articles a
		WHERE a.feed_id = ?
		AND a.published_at >= datetime('now', '-90 days')
		AND NOT EXISTS (
			SELECT 1 FROM user_articles ua
			WHERE ua.article_id = a.id
			AND ua.user_id = ?
			AND ua.is_read = 1
		)
	`

	var count int
	err := db.QueryRow(query, feedID, userID).Scan(&count)
	if err != nil {
		return 0, err
	}

	return count, nil
}

// CleanupOrphanedUserArticles removes user_articles that reference articles from feeds
// the user is no longer subscribed to. Only cleans up articles older than the specified number of days.
// Returns the number of records deleted.
func (db *DB) CleanupOrphanedUserArticles(olderThanDays int) (int, error) {
	var query string
	var result sql.Result
	var err error

	if olderThanDays == 0 {
		// Clean up all orphaned user articles regardless of age
		query = `
			DELETE FROM user_articles
			WHERE rowid IN (
				SELECT ua.rowid
				FROM user_articles ua
				JOIN articles a ON ua.article_id = a.id
				LEFT JOIN user_feeds uf ON ua.user_id = uf.user_id AND a.feed_id = uf.feed_id
				WHERE uf.user_id IS NULL
			)
		`
		result, err = db.Exec(query)
	} else {
		// Clean up orphaned user articles older than the specified number of days
		query = `
			DELETE FROM user_articles
			WHERE rowid IN (
				SELECT ua.rowid
				FROM user_articles ua
				JOIN articles a ON ua.article_id = a.id
				LEFT JOIN user_feeds uf ON ua.user_id = uf.user_id AND a.feed_id = uf.feed_id
				WHERE uf.user_id IS NULL
				AND a.created_at < datetime('now', '-' || ? || ' days')
			)
		`
		result, err = db.Exec(query, olderThanDays)
	}

	if err != nil {
		return 0, fmt.Errorf("failed to cleanup orphaned user articles: %w", err)
	}

	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return 0, fmt.Errorf("failed to get rows affected: %w", err)
	}

	return int(rowsAffected), nil
}

// GetUserArticleHistoryPage returns up to limit of userID's read/starred
// records in article ID order, starting after cursor. The returned cursor is
// empty after the last page.
func (db *DB) GetUserArticleHistoryPage(userID int, cursor string, limit int) ([]UserArticleRecord, string, error) {
	afterID := 0
	if cursor != "" {
		id, err := strconv.Atoi(cursor)
		if err != nil {
			return nil, "", fmt.Errorf("invalid cursor: %w", err)
		}
		afterID = id
	}

	query := `SELECT ua.article_id, COALESCE(a.feed_id, 0), COALESCE(a.title, ''), COALESCE(a.url, ''),
		a.published_at, ua.is_read, ua.is_starred
		FROM user_articles ua
		LEFT JOIN articles a ON a.id = ua.article_id
		WHERE ua.user_id = ? AND ua.article_id > ?
		ORDER BY ua.article_id
		LIMIT ?`

	rows, err := db.Query(query, userID, afterID, limit)
	if err != nil {
		return nil, "", err
	}
	defer func() { _ = rows.Close() }()

	records := []UserArticleRecord{}
	for rows.Next() {
		var r UserArticleRecord
		var publishedAt sql.NullTime
		if err := rows.Scan(&r.ArticleID, &r.FeedID, &r.Title, &r.URL, &publishedAt, &r.IsRead, &r.IsStarred); err != nil {
			return nil, "", err
		}
		if publishedAt.Valid {
			r.PublishedAt = publishedAt.Time
		}
		records = append(records, r)
	}
	if err := rows.Err(); err != nil {
		return nil, "", err
	}

	next := ""
	if len(records) == limit {
		next = strconv.Itoa(records[len(records)-1].ArticleID)
	}
	return records, next, nil
}

// Subscription management methods
func (db *DB) UpdateUserSubscription(userID int, status, subscriptionID string, lastPaymentDate, nextBillingDate time.Time) error {
	// Redact subscription ID for security - only log prefix for debugging
	redactedSubID := "***"
	if len(subscriptionID) > 8 {
		redactedSubID = subscriptionID[:8] + "***"
	}
	log.Printf("UpdateUserSubscription - Updating user %d: status=%s, subscriptionID=%s, lastPaymentDate=%v, nextBillingDate=%v",
		userID, status, redactedSubID, lastPaymentDate, nextBillingDate)

	query := `UPDATE users SET subscription_status = ?, subscription_id = ?, last_payment_date = ?, next_billing_date = ? WHERE id = ?`
	if err := updateUserRow(db, userID, query, status, subscriptionID, lastPaymentDate, nextBillingDate, userID); err != nil {
		log.Printf("ERROR: UpdateUserSubscription - %v", err)
		return err
	}
	return nil
}

// updateUserRow runs an UPDATE against the users row for userID and returns
// an error wrapping ErrUserNotFound if no such row exists.
func updateUserRow(exec interface {
	Exec(query string, args ...interface{}) (sql.Result, error)
}, userID int, query string, args ...interface{}) error {
	result, err := exec.Exec(query, args...)
	if err != nil {
		return err
	}
	rowsAffected, err := result.RowsAffected()
	if err != nil {
		return err
	}
	if rowsAffected == 0 {
		return fmt.Errorf("no user with ID %d: %w", userID, ErrUserNotFound)
	}
	return nil
}

func (db *DB) IsUserSubscriptionActive(userID int) (bool, error) {
	query := `SELECT subscription_status, trial_ends_at, is_admin, free_months_remaining FROM users WHERE id = ?`

	var status string
	var trialEndsAt time.Time
	var isAdmin bool
	var freeMonths int
	err := db.QueryRow(query, userID).Scan(&status, &trialEndsAt, &isAdmin, &freeMonths)
	if err != nil {
		return false, err
	}

	// User is active if:
	// 1. They're an admin user (unlimited access), OR
	// 2. They have an active paid subscription, OR
	// 3. They're on trial and trial hasn't expired, OR
	// 4. They have free months remaining
	if isAdmin {
		return true, nil
	}

	if status == "active" {
		return true, nil
	}

	if status == "trial" && time.Now().Before(trialEndsAt) {
		return true, nil
	}

	if freeMonths > 0 {
		return true, nil
	}

	return false, nil
}

func (db *DB) GetUserFeedCount(userID int) (int, error) {
	query := `SELECT COUNT(*) FROM user_feeds WHERE user_id = ?`

	var count int
	err := db.QueryRow(query, userID).Scan(&count)
	return count, err
}

func (db *DB) UpdateUserMaxArticlesOnFeedAdd(userID int, maxArticles int) error {
	query := `UPDATE users SET max_articles_on_feed_add = ? WHERE id = ?`
	return updateUserRow(db, userID, query, maxArticles, userID)
}

// SetDeletionRequestedAt records that userID asked to delete their account, so
// that a deletion left incomplete by an outage is retried by the data
// retention run and a re-sign-in before it completes is refused.
func (db *DB) SetDeletionRequestedAt(userID int, at time.Time) error {
	query := `UPDATE users SET deletion_requested_at = ? WHERE id = ?`
	return updateUserRow(db, userID, query, at, userID)
}

// Admin management methods
func (db *DB) SetUserAdmin(userID int, isAdmin bool) error {
	query := `UPDATE users SET is_admin = ? WHERE id = ?`
	return updateUserRow(db, userID, query, isAdmin, userID)
}

func (db *DB) SetUserAdminAtomic(targetID, callerID int, isAdmin bool) error {
	tx, err := db.Begin()
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback() }()

	if targetID == callerID && !isAdmin {
		return ErrSelfDemotion
	}

	if err = updateUserRow(tx, targetID, `UPDATE users SET is_admin = ? WHERE id = ?`, isAdmin, targetID); err != nil {
		return err
	}
	return tx.Commit()
}

func (db *DB) GrantFreeMonths(userID int, months int) error {
	// Get current free months and add the new ones
	query := `UPDATE users SET free_months_remaining = COALESCE(free_months_remaining, 0) + ? WHERE id = ?`
	return updateUserRow(db, userID, query, months, userID)
}

func (db *DB) GetUserByEmail(email string) (*User, error) {
	query := `SELECT id, google_id, email, name, avatar, created_at,
			  COALESCE(subscription_status, 'trial') as subscription_status,
			  COALESCE(subscription_id, '') as subscription_id,
			  trial_ends_at, last_payment_date, next_billing_date,
			  COALESCE(is_admin, 0) as is_admin,
			  COALESCE(free_months_remaining, 0) as free_months_remaining,
			  COALESCE(max_articles_on_feed_add, 100) as max_articles_on_feed_add,
			  deletion_requested_at
			  FROM users WHERE email = ?`

	var user User
	var trialEndsAt sql.NullTime
	var lastPaymentDate sql.NullTime
	var nextBillingDate sql.NullTime
	var deletionRequestedAt sql.NullTime

	err := db.QueryRow(query, email).Scan(
		&user.ID, &user.GoogleID, &user.Email, &user.Name, &user.Avatar,
		&user.CreatedAt, &user.SubscriptionStatus, &user.SubscriptionID,
		&trialEndsAt, &lastPaymentDate, &nextBillingDate, &user.IsAdmin, &user.FreeMonthsRemaining, &user.MaxArticlesOnFeedAdd,
		&deletionRequestedAt,
	)

	if err != nil {
		return nil, err
	}

	// Handle nullable datetime fields
	if trialEndsAt.Valid {
		user.TrialEndsAt = trialEndsAt.Time
	} else {
		// Set default trial end date if not set
		user.TrialEndsAt = user.CreatedAt.AddDate(0, 0, 30)
	}

	if lastPaymentDate.Valid {
		user.LastPaymentDate = lastPaymentDate.Time
	}

	if nextBillingDate.Valid {
		user.NextBillingDate = nextBillingDate.Time
	}

	if deletionRequestedAt.Valid {
		user.DeletionRequestedAt = deletionRequestedAt.Time
	}

	return &user, nil
}

// Session methods for SQLite
func (db *DB) CreateSession(session *Session) error {
	query := `INSERT INTO sessions (id, user_id, created_at, expires_at) VALUES (?, ?, ?, ?)`
	_, err := db.Exec(query, session.ID, session.UserID, session.CreatedAt, session.ExpiresAt)
	return err
}

func (db *DB) GetSession(sessionID string) (*Session, error) {
	query := `SELECT id, user_id, created_at, expires_at FROM sessions WHERE id = ?`

	var session Session
	err := db.QueryRow(query, sessionID).Scan(
		&session.ID,
		&session.UserID,
		&session.CreatedAt,
		&session.ExpiresAt,
	)

	if err == sql.ErrNoRows {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}

	return &session, nil
}

func (db *DB) UpdateSessionExpiry(sessionID string, newExpiry time.Time) error {
	query := `UPDATE sessions SET expires_at = ? WHERE id = ?`
	_, err := db.Exec(query, newExpiry, sessionID)
	return err
}

func (db *DB) DeleteSession(sessionID string) error {
	query := `DELETE FROM sessions WHERE id = ?`
	_, err := db.Exec(query, sessionID)
	return err
}

func (db *DB) DeleteExpiredSessions() error {
	query := `DELETE FROM sessions WHERE expires_at < ?`
	_, err := db.Exec(query, time.Now())
	return err
}

func (db *DB) DeleteUserSessions(userID int) error {
	_, err := db.Exec(`DELETE FROM sessions WHERE user_id = ?`, userID)
	return err
}

// DeleteUserAccount deletes userID's account and everything tied to it:
// read/starred state, feed subscriptions, sessions, last-activity record, and
// the user row. Audit log entries are kept for the admin trail but
// pseudonymized: the user's email is replaced, and the IP address of actions
// the user performed as an admin is cleared. Shared feeds and articles are
// untouched. Deleting an account that is already gone succeeds, so the call
// is safe to retry.
func (db *DB) DeleteUserAccount(userID int) error {
	pseudonym := DeletedUserPseudonym(userID)
	statements := []struct {
		query string
		args  []interface{}
	}{
		{`DELETE FROM user_articles WHERE user_id = ?`, []interface{}{userID}},
		{`DELETE FROM user_feeds WHERE user_id = ?`, []interface{}{userID}},
		{`DELETE FROM sessions WHERE user_id = ?`, []interface{}{userID}},
		{`DELETE FROM user_activity WHERE user_id = ?`, []interface{}{userID}},
		{`UPDATE audit_logs SET target_user_email = ? WHERE target_user_id = ?`, []interface{}{pseudonym, userID}},
		{`UPDATE audit_logs SET admin_email = ?, ip_address = '' WHERE admin_user_id = ?`, []interface{}{pseudonym, userID}},
		{`DELETE FROM users WHERE id = ?`, []interface{}{userID}},
	}

	tx, err := db.Begin()
	if err != nil {
		return err
	}
	for _, stmt := range statements {
		if _, err := tx.Exec(stmt.query, stmt.args...); err != nil {
			_ = tx.Rollback()
			return err
		}
	}
	return tx.Commit()
}

func (db *DB) RecordUserActivity(userID int, at time.Time) error {
	_, err := db.Exec(`INSERT OR REPLACE INTO user_activity (user_id, last_seen_at) VALUES (?, ?)`, userID, at)
	return err
}

// GetUserLastSeen returns when userID was last active, or the zero time if no
// activity has been recorded.
func (db *DB) GetUserLastSeen(userID int) (time.Time, error) {
	var lastSeen time.Time
	err := db.QueryRow(`SELECT last_seen_at FROM user_activity WHERE user_id = ?`, userID).Scan(&lastSeen)
	if err == sql.ErrNoRows {
		return time.Time{}, nil
	}
	return lastSeen, err
}

func (db *DB) GetUserRetentionInfo() ([]UserRetentionInfo, error) {
	rows, err := db.Query(`SELECT u.id, COALESCE(u.subscription_status, 'trial'), COALESCE(u.is_admin, 0),
		COALESCE(u.free_months_remaining, 0), u.created_at, u.trial_ends_at, a.last_seen_at, u.deletion_requested_at
		FROM users u LEFT JOIN user_activity a ON a.user_id = u.id`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	infos := []UserRetentionInfo{}
	for rows.Next() {
		var info UserRetentionInfo
		var trialEndsAt, lastSeen, deletionRequestedAt sql.NullTime
		if err := rows.Scan(&info.UserID, &info.SubscriptionStatus, &info.IsAdmin, &info.FreeMonthsRemaining, &info.CreatedAt, &trialEndsAt, &lastSeen, &deletionRequestedAt); err != nil {
			return nil, err
		}
		if trialEndsAt.Valid {
			info.TrialEndsAt = trialEndsAt.Time
		} else {
			info.TrialEndsAt = info.CreatedAt.AddDate(0, 0, 30)
		}
		if lastSeen.Valid {
			info.LastSeenAt = lastSeen.Time
		}
		if deletionRequestedAt.Valid {
			info.DeletionRequestedAt = deletionRequestedAt.Time
		}
		infos = append(infos, info)
	}
	return infos, rows.Err()
}

// GetAllUserFeedSubscriptions returns every user's feed subscriptions.
func (db *DB) GetAllUserFeedSubscriptions() ([]UserFeed, error) {
	rows, err := db.Query(`SELECT user_id, feed_id FROM user_feeds`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	subs := []UserFeed{}
	for rows.Next() {
		var sub UserFeed
		if err := rows.Scan(&sub.UserID, &sub.FeedID); err != nil {
			return nil, err
		}
		subs = append(subs, sub)
	}
	return subs, rows.Err()
}

// ClearAuditLogIPsBefore blanks the IP address of audit log entries older
// than cutoff and returns how many entries changed.
func (db *DB) ClearAuditLogIPsBefore(cutoff time.Time) (int, error) {
	result, err := db.Exec(`UPDATE audit_logs SET ip_address = '' WHERE timestamp < ? AND ip_address IS NOT NULL AND ip_address != ''`, cutoff)
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	return int(n), err
}

// CreateAccountTombstone stores expires_at in UTC, truncated to the second,
// so that SQLite's text comparison of DATETIME values orders it correctly. A
// NULL expires_at means the tombstone never expires.
func (db *DB) CreateAccountTombstone(id string, expiresAt time.Time) error {
	var expires sql.NullTime
	if !expiresAt.IsZero() {
		expires = sql.NullTime{Time: expiresAt.UTC().Truncate(time.Second), Valid: true}
	}
	_, err := db.Exec(`
		INSERT INTO account_tombstones (id, deleted_at, expires_at) VALUES (?, ?, ?)
		ON CONFLICT(id) DO UPDATE SET
			deleted_at = excluded.deleted_at,
			expires_at = CASE
				WHEN account_tombstones.expires_at IS NULL OR excluded.expires_at IS NULL THEN NULL
				ELSE MAX(account_tombstones.expires_at, excluded.expires_at)
			END`, id, time.Now(), expires)
	return err
}

func (db *DB) HasAccountTombstone(id string) (bool, error) {
	var count int
	err := db.QueryRow(`SELECT COUNT(*) FROM account_tombstones WHERE id = ? AND (expires_at IS NULL OR expires_at > ?)`,
		id, time.Now().UTC().Truncate(time.Second)).Scan(&count)
	return count > 0, err
}

func (db *DB) DeleteExpiredAccountTombstones(now time.Time) (int, error) {
	result, err := db.Exec(`DELETE FROM account_tombstones WHERE expires_at IS NOT NULL AND expires_at <= ?`,
		now.UTC().Truncate(time.Second))
	if err != nil {
		return 0, err
	}
	n, err := result.RowsAffected()
	return int(n), err
}

func (db *DB) GetUserSessions(userID int) ([]Session, error) {
	query := `SELECT id, user_id, created_at, expires_at FROM sessions WHERE user_id = ? ORDER BY created_at`
	rows, err := db.Query(query, userID)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	sessions := []Session{}
	for rows.Next() {
		var session Session
		if err := rows.Scan(&session.ID, &session.UserID, &session.CreatedAt, &session.ExpiresAt); err != nil {
			return nil, err
		}
		sessions = append(sessions, session)
	}
	return sessions, rows.Err()
}

// Audit log methods for SQLite
func (db *DB) CreateAuditLog(log *AuditLog) error {
	query := `INSERT INTO audit_logs
		(timestamp, admin_user_id, admin_email, operation_type, target_user_id, target_user_email,
		 operation_details, ip_address, result, error_message)
		VALUES (?, ?, ?, ?, ?, ?, ?, ?, ?, ?)`

	result, err := db.Exec(query,
		log.Timestamp,
		log.AdminUserID,
		log.AdminEmail,
		log.OperationType,
		log.TargetUserID,
		log.TargetUserEmail,
		log.OperationDetails,
		log.IPAddress,
		log.Result,
		log.ErrorMessage,
	)
	if err != nil {
		return err
	}

	id, err := result.LastInsertId()
	if err != nil {
		return err
	}
	log.ID = int(id)
	return nil
}

func (db *DB) GetAuditLogs(limit, offset int, filters map[string]interface{}) ([]AuditLog, error) {
	query := `SELECT id, timestamp, admin_user_id, admin_email, operation_type,
		target_user_id, target_user_email, operation_details, ip_address, result, error_message
		FROM audit_logs WHERE 1=1`

	args := []interface{}{}

	// Apply filters
	if userID, ok := filters["admin_user_id"]; ok {
		query += " AND admin_user_id = ?"
		args = append(args, userID)
	}
	if targetUserID, ok := filters["target_user_id"]; ok {
		query += " AND target_user_id = ?"
		args = append(args, targetUserID)
	}
	if opType, ok := filters["operation_type"]; ok {
		query += " AND operation_type = ?"
		args = append(args, opType)
	}

	query += " ORDER BY timestamp DESC LIMIT ? OFFSET ?"
	args = append(args, limit, offset)

	rows, err := db.Query(query, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()

	var logs []AuditLog
	for rows.Next() {
		var log AuditLog
		var adminUserID sql.NullInt64
		var targetUserID sql.NullInt64
		var targetUserEmail sql.NullString
		var operationDetails sql.NullString
		var ipAddress sql.NullString
		var errorMessage sql.NullString

		err := rows.Scan(
			&log.ID,
			&log.Timestamp,
			&adminUserID,
			&log.AdminEmail,
			&log.OperationType,
			&targetUserID,
			&targetUserEmail,
			&operationDetails,
			&ipAddress,
			&log.Result,
			&errorMessage,
		)
		if err != nil {
			return nil, err
		}

		if adminUserID.Valid {
			log.AdminUserID = int(adminUserID.Int64)
		}
		if targetUserID.Valid {
			log.TargetUserID = int(targetUserID.Int64)
		}
		if targetUserEmail.Valid {
			log.TargetUserEmail = targetUserEmail.String
		}
		if operationDetails.Valid {
			log.OperationDetails = operationDetails.String
		}
		if ipAddress.Valid {
			log.IPAddress = ipAddress.String
		}
		if errorMessage.Valid {
			log.ErrorMessage = errorMessage.String
		}

		logs = append(logs, log)
	}

	return logs, nil
}
