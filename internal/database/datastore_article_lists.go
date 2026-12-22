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

	// maxSearchTitlesPerFeed and maxSearchRounds bound the titles one search
	// request reads. A search that reaches them returns a short page with a
	// cursor.
	maxSearchTitlesPerFeed = 500
	maxSearchRounds        = 4
)

// articleTitleProjection holds the fields a title search reads. Projections
// come from the index alone, so a search never reads article content.
type articleTitleProjection struct {
	PublishedAt time.Time `datastore:"published_at"`
	Title       string    `datastore:"title"`
}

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
// search, so this reads titles and matches them here. A page can be short,
// or empty, and still have a cursor for the older articles not yet read.
func (db *DatastoreDB) SearchUserArticlesPaginated(userID int, query string, limit int, cursor string) (*ArticlePaginationResult, error) {
	return db.searchUserArticles(userID, query, limit, cursor, maxSearchTitlesPerFeed)
}

func (db *DatastoreDB) searchUserArticles(userID int, query string, limit int, cursor string, window int) (*ArticlePaginationResult, error) {
	defer logSlowQuery("SearchUserArticlesPaginated", time.Now())
	ctx, cancel := newDatastoreContext()
	defer cancel()

	pos, err := scanPositionFromCursor(cursor)
	if err != nil {
		return nil, err
	}
	feedIDs, feedTitles, err := db.userFeedTitles(userID)
	if err != nil {
		return nil, err
	}

	matches := titleMatcher(query)
	var found []articleRef
	exhausted := false
	for round := 0; round < maxSearchRounds && !exhausted && len(found) <= limit; round++ {
		refs, frontier, err := db.matchingArticleRefs(ctx, feedIDs, pos, window, matches)
		if err != nil {
			return nil, err
		}
		// A feed with a full window may have more articles at or below its
		// oldest one, so matches count only above the newest such time, the
		// frontier, and the next round starts there. If a whole window
		// shares one time, the scan cannot advance that way: take what was
		// read and go strictly below it.
		stuck := !frontier.IsZero() && pos.inclusive && frontier.Equal(pos.at)
		for _, ref := range refs {
			if frontier.IsZero() || ref.publishedAt.After(frontier) || (stuck && ref.publishedAt.Equal(frontier)) {
				found = append(found, ref)
			}
		}
		exhausted = frontier.IsZero()
		pos = scanPosition{at: frontier, id: math.MaxInt64, inclusive: true}
		if stuck {
			pos.id = 0
			pos.inclusive = false
		}
	}
	sortArticleRefs(found)

	result, err := db.articlePage(ctx, userID, found, limit, feedTitles)
	if err != nil {
		return nil, err
	}
	if result.NextCursor == "" && !exhausted {
		result.NextCursor = encodeSQLiteCursor(int(pos.id), pos.at)
	}
	return result, nil
}

// matchingArticleRefs reads up to window titles per feed, newest first from
// pos, and returns the articles that match. frontier is the newest time at
// which some feed's window ended, or zero if every feed was read to its end.
func (db *DatastoreDB) matchingArticleRefs(ctx context.Context, feedIDs []int64, pos scanPosition, window int, matches func(string) bool) (refs []articleRef, frontier time.Time, err error) {
	type feedResult struct {
		refs   []articleRef
		oldest time.Time // zero unless the window was full
	}
	results := make([]feedResult, len(feedIDs))
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(maxConcurrentFeedProjections)
	for i, fid := range feedIDs {
		g.Go(func() error {
			query := datastore.NewQuery("Article").FilterField("feed_id", "=", fid)
			if !pos.at.IsZero() {
				op := "<"
				if pos.inclusive {
					op = "<="
				}
				query = query.FilterField("published_at", op, pos.at)
			}
			query = query.Order("-published_at").Limit(window).Project("published_at", "title")

			var rows []articleTitleProjection
			keys, err := db.client.GetAll(gctx, query, &rows)
			if err != nil {
				return fmt.Errorf("failed to read article titles for feed %d: %w", fid, err)
			}
			for j, row := range rows {
				ref := articleRef{key: keys[j], feedID: fid, publishedAt: row.PublishedAt}
				if pos.admits(ref) && matches(row.Title) {
					results[i].refs = append(results[i].refs, ref)
				}
			}
			if len(rows) == window {
				results[i].oldest = rows[len(rows)-1].PublishedAt
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, time.Time{}, err
	}
	for _, r := range results {
		refs = append(refs, r.refs...)
		if r.oldest.After(frontier) {
			frontier = r.oldest
		}
	}
	return refs, frontier, nil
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
