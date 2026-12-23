package database

import (
	"context"
	"errors"
	"fmt"
	"log"
	"math"
	"strconv"
	"strings"
	"time"

	"cloud.google.com/go/datastore"
	"golang.org/x/sync/errgroup"
)

const (
	// maxStarredArticles bounds how many starred records one request reads.
	// UserArticle has no publish time to sort by, so every page reads them all.
	maxStarredArticles = 2000

	// starredArticleChunk is how many full articles are held in memory at
	// once while their publish times are read.
	starredArticleChunk = 100

	// A search reads titles in rounds. Each round at least doubles how far
	// back it has read each feed, by between minSearchWindow and
	// maxSearchWindow titles: most searches need few, and a feed with a long
	// history would otherwise take many round trips. After searchTimeBudget a
	// request starts no more rounds and returns a short page with a cursor, so
	// that recent matches show while older titles are read.
	minSearchWindow  = 500
	maxSearchWindow  = 2000
	searchTimeBudget = time.Second
)

func scanPositionFromCursor(cursor string) (scanPosition, error) {
	if cursor == "" {
		return scanPosition{}, nil
	}
	data, err := decodeSQLiteCursor(cursor)
	if err != nil {
		return scanPosition{}, fmt.Errorf("invalid cursor: %w", err)
	}
	return scanPosition{at: data.PublishedAt, id: int64(data.ID), inclusive: true}, nil
}

// userFeedTitles returns the user's subscribed feed IDs and their titles.
func (db *DatastoreDB) userFeedTitles(userID int) ([]int64, map[int]string, error) {
	feeds, err := db.GetUserFeeds(userID)
	if err != nil {
		return nil, nil, fmt.Errorf("failed to get user feeds: %w", err)
	}
	ids := make([]int64, len(feeds))
	titles := make(map[int]string, len(feeds))
	for i, feed := range feeds {
		ids[i] = int64(feed.ID)
		titles[feed.ID] = feed.Title
	}
	return ids, titles, nil
}

// GetUserStarredArticlesPaginated returns the user's starred articles from
// subscribed feeds, newest first.
func (db *DatastoreDB) GetUserStarredArticlesPaginated(userID, limit int, cursor string) (*ArticlePaginationResult, error) {
	defer logSlowQuery("GetUserStarredArticlesPaginated", time.Now())
	ctx, cancel := newDatastoreContext()
	defer cancel()

	pos, err := scanPositionFromCursor(cursor)
	if err != nil {
		return nil, err
	}
	_, feedTitles, err := db.userFeedTitles(userID)
	if err != nil {
		return nil, err
	}

	query := datastore.NewQuery("UserArticle").
		FilterField("user_id", "=", int64(userID)).
		FilterField("is_starred", "=", true).
		KeysOnly().
		Limit(maxStarredArticles)
	userArticleKeys, err := db.client.GetAll(ctx, query, nil)
	if err != nil {
		return nil, fmt.Errorf("failed to query starred articles: %w", err)
	}
	if len(userArticleKeys) == maxStarredArticles {
		log.Printf("User %d has reached the limit of %d listed starred articles", userID, maxStarredArticles)
	}

	articleKeys := make([]*datastore.Key, 0, len(userArticleKeys))
	for _, key := range userArticleKeys {
		// Key names are "<user_id>_<article_id>".
		_, idStr, _ := strings.Cut(key.Name, "_")
		id, err := strconv.ParseInt(idStr, 10, 64)
		if err != nil {
			return nil, fmt.Errorf("invalid UserArticle key %q: %w", key.Name, err)
		}
		articleKeys = append(articleKeys, datastore.IDKey("Article", id, nil))
	}

	var refs []articleRef
	for start := 0; start < len(articleKeys); start += starredArticleChunk {
		keys := articleKeys[start:min(start+starredArticleChunk, len(articleKeys))]
		entities := make([]ArticleEntity, len(keys))
		found, err := getExisting(ctx, db.client, keys, entities)
		if err != nil {
			return nil, fmt.Errorf("failed to get starred articles: %w", err)
		}
		for i, entity := range entities {
			if _, subscribed := feedTitles[int(entity.FeedID)]; !found[i] || !subscribed {
				continue
			}
			ref := articleRef{key: keys[i], feedID: entity.FeedID, publishedAt: entity.PublishedAt}
			if pos.admits(ref) {
				refs = append(refs, ref)
			}
		}
	}
	sortArticleRefs(refs)

	result, err := db.articlePage(ctx, userID, refs, limit, feedTitles)
	if err != nil {
		return nil, err
	}
	for i := range result.Articles {
		// The query established this; a failed status read must not undo it.
		result.Articles[i].IsStarred = true
	}
	return result, nil
}

// SearchUserArticlesPaginated returns articles from the user's feeds whose
// titles contain every word of query, newest first. Datastore has no text
// search, so this matches titles here, from a cache that can be a few minutes
// old. A page can be short, or empty, and still have a cursor for the older
// articles not yet read.
func (db *DatastoreDB) SearchUserArticlesPaginated(userID int, query string, limit int, cursor string) (*ArticlePaginationResult, error) {
	return db.searchUserArticles(userID, query, limit, cursor, minSearchWindow)
}

func (db *DatastoreDB) searchUserArticles(userID int, query string, limit int, cursor string, minWindow int) (*ArticlePaginationResult, error) {
	start := time.Now()
	defer logSlowQuery("SearchUserArticlesPaginated", start)
	ctx, cancel := newDatastoreContext()
	defer cancel()

	pos, err := scanPositionFromCursor(cursor)
	if err != nil {
		return nil, err
	}
	feedIDs, feedNames, err := db.userFeedTitles(userID)
	if err != nil {
		return nil, err
	}

	matches := titleMatcher(query)
	feeds := db.titles.get(feedIDs)
	titles := make([]titleSnapshot, len(feeds))
	for i, feed := range feeds {
		titles[i] = feed.snapshot()
	}
	var found []articleRef
	var frontier time.Time
	for {
		// A feed not read to its end may have more articles at or below its
		// oldest title so far. Matches count only above the newest such time,
		// the frontier.
		frontier = time.Time{}
		unread := false
		for _, t := range titles {
			if t.complete {
				continue
			}
			if len(t.rows) == 0 {
				unread = true
			} else if oldest := t.rows[len(t.rows)-1].publishedAt; oldest.After(frontier) {
				frontier = oldest
			}
		}
		if !unread {
			found = matchingTitles(feedIDs, titles, pos, frontier, matches)
			if frontier.IsZero() || len(found) > limit {
				break
			}
			// The budget applies once the scan is past the cursor, so that
			// every request gets further than the one before it.
			if time.Since(start) > searchTimeBudget && (pos.at.IsZero() || frontier.Before(pos.at)) {
				break
			}
		}
		if err := db.readTitles(ctx, feeds, titles, minWindow); errors.Is(err, errTitleCacheFull) {
			// Going back further, now or from a cursor, would need more memory
			// than there is, so the results end here.
			log.Printf("Search for user %d stopped at the title cache's limit, at %s", userID, frontier.Format(time.DateOnly))
			frontier = time.Time{}
			break
		} else if err != nil {
			return nil, err
		}
	}
	sortArticleRefs(found)

	result, err := db.articlePage(ctx, userID, found, limit, feedNames)
	if err != nil {
		return nil, err
	}
	if result.NextCursor == "" && !frontier.IsZero() {
		result.NextCursor = encodeSQLiteCursor(math.MaxInt64, frontier)
	}
	return result, nil
}

// readTitles reads another window of every feed that has more, and updates
// titles.
func (db *DatastoreDB) readTitles(ctx context.Context, feeds []*feedTitles, titles []titleSnapshot, minWindow int) error {
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(maxConcurrentFeedProjections)
	for i, feed := range feeds {
		if titles[i].complete {
			continue
		}
		g.Go(func() error {
			have := len(titles[i].rows)
			window := max(minWindow, min(have, maxSearchWindow))
			var err error
			titles[i], err = db.titles.readPast(gctx, db.client, feed, have, window)
			return err
		})
	}
	return g.Wait()
}

// matchingTitles returns the articles from pos on that match and are newer
// than frontier.
func matchingTitles(feedIDs []int64, titles []titleSnapshot, pos scanPosition, frontier time.Time, matches func(string) bool) []articleRef {
	var refs []articleRef
	for i, t := range titles {
		for _, row := range t.rows {
			if !frontier.IsZero() && !row.publishedAt.After(frontier) {
				break
			}
			ref := articleRef{key: datastore.IDKey("Article", row.id, nil), feedID: feedIDs[i], publishedAt: row.publishedAt}
			if pos.admits(ref) && matches(row.title) {
				refs = append(refs, ref)
			}
		}
	}
	return refs
}

// articlePage loads the first limit of refs, which are sorted, and sets a
// cursor if there are more.
func (db *DatastoreDB) articlePage(ctx context.Context, userID int, refs []articleRef, limit int, feedTitles map[int]string) (*ArticlePaginationResult, error) {
	result := &ArticlePaginationResult{Articles: []Article{}}
	if len(refs) > limit {
		refs = refs[:limit]
		last := refs[limit-1]
		result.NextCursor = encodeSQLiteCursor(int(last.key.ID), last.publishedAt)
	}
	if len(refs) == 0 {
		return result, nil
	}

	statuses := make(map[int64]UserArticleEntity, len(refs))
	db.loadUserArticleStatuses(ctx, userID, refs, statuses)

	keys := make([]*datastore.Key, len(refs))
	for i, ref := range refs {
		keys[i] = ref.key
	}
	entities := make([]ArticleEntity, len(keys))
	found, err := getExisting(ctx, db.client, keys, entities)
	if err != nil {
		return nil, fmt.Errorf("failed to fetch articles: %w", err)
	}
	for i, entity := range entities {
		if !found[i] {
			continue
		}
		status := statuses[keys[i].ID]
		result.Articles = append(result.Articles, Article{
			ID:          int(keys[i].ID),
			FeedID:      int(entity.FeedID),
			FeedTitle:   feedTitles[int(entity.FeedID)],
			Title:       entity.Title,
			URL:         entity.URL,
			Description: entity.Description,
			Author:      entity.Author,
			PublishedAt: entity.PublishedAt,
			CreatedAt:   entity.CreatedAt,
			IsRead:      status.IsRead,
			IsStarred:   status.IsStarred,
		})
	}
	return result, nil
}

// getExisting is GetMulti that reports missing entities in found rather than
// as an error.
func getExisting(ctx context.Context, client *datastore.Client, keys []*datastore.Key, dst []ArticleEntity) (found []bool, err error) {
	found = make([]bool, len(keys))
	err = client.GetMulti(ctx, keys, dst)
	var multiErr datastore.MultiError
	if err != nil && !errors.As(err, &multiErr) {
		return nil, err
	}
	for i := range keys {
		if multiErr != nil && multiErr[i] != nil {
			if !errors.Is(multiErr[i], datastore.ErrNoSuchEntity) {
				return nil, multiErr[i]
			}
			continue
		}
		found[i] = true
	}
	return found, nil
}
