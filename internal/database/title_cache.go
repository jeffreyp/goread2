package database

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"cloud.google.com/go/datastore"
	"google.golang.org/api/iterator"
)

const (
	// titleCacheTTL is how long search may miss a new article. It is long
	// enough to cover typing a query and paging through its results.
	titleCacheTTL = 5 * time.Minute

	// A search that starts with the cache above softTitleCacheBytes empties it
	// first, and one that takes it above hardTitleCacheBytes reads no further.
	// The gap leaves every search room to read. At a typical title length the
	// soft limit is over 100,000 titles.
	softTitleCacheBytes = 16 << 20
	hardTitleCacheBytes = 32 << 20

	// cachedTitleOverhead approximates a cachedTitle without its text,
	// counting the spare capacity of the slice it is in.
	cachedTitleOverhead = 80
)

// errTitleCacheFull stops a search at hardTitleCacheBytes.
var errTitleCacheFull = errors.New("title cache is full")

// articleTitleProjection holds the fields a title search reads. Projections
// come from the index alone, so a search never reads article content.
type articleTitleProjection struct {
	PublishedAt time.Time `datastore:"published_at"`
	Title       string    `datastore:"title"`
}

type cachedTitle struct {
	id          int64
	publishedAt time.Time
	title       string // lower case
}

// feedTitles holds one feed's titles, newest first, as far back as a search
// has needed them.
type feedTitles struct {
	feedID  int64
	expires time.Time
	bytes   atomic.Int64

	mu       sync.Mutex
	rows     []cachedTitle
	next     *datastore.Cursor // where rows ends, nil before the first read
	complete bool              // rows reaches the feed's oldest article
}

// titleCache keeps article titles in memory between searches. Decoding them
// is most of the cost of a search, and typing a query runs several searches
// over the same titles.
type titleCache struct {
	mu    sync.Mutex
	feeds map[int64]*feedTitles
	bytes atomic.Int64

	softLimit, hardLimit int64
}

func newTitleCache() *titleCache {
	return &titleCache{
		feeds:     make(map[int64]*feedTitles),
		softLimit: softTitleCacheBytes,
		hardLimit: hardTitleCacheBytes,
	}
}

// get returns the entries for feedIDs, in order, with an empty one for each
// feed that is missing or expired. The caller can keep using the entries
// after they leave the cache.
func (c *titleCache) get(feedIDs []int64) []*feedTitles {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.bytes.Load() > c.softLimit {
		c.feeds = make(map[int64]*feedTitles)
		c.bytes.Store(0)
	}
	now := time.Now()
	for id, entry := range c.feeds {
		if now.After(entry.expires) {
			c.bytes.Add(-entry.bytes.Load())
			delete(c.feeds, id)
		}
	}
	entries := make([]*feedTitles, len(feedIDs))
	for i, id := range feedIDs {
		entry := c.feeds[id]
		if entry == nil {
			entry = &feedTitles{feedID: id, expires: now.Add(titleCacheTTL)}
			c.feeds[id] = entry
		}
		entries[i] = entry
	}
	return entries
}

// titleSnapshot is what a feedTitles held at one moment. Rows are only ever
// appended, so it stays valid while others read further.
type titleSnapshot struct {
	rows     []cachedTitle
	complete bool
}

func (f *feedTitles) snapshot() titleSnapshot {
	f.mu.Lock()
	defer f.mu.Unlock()
	return titleSnapshot{f.rows, f.complete}
}

// readPast makes f hold more than have rows, reading up to window more. It
// reads nothing if another search has already done so, or if f is complete,
// and returns errTitleCacheFull if there is no room.
func (c *titleCache) readPast(ctx context.Context, client *datastore.Client, f *feedTitles, have, window int) (titleSnapshot, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.complete || len(f.rows) > have {
		return titleSnapshot{f.rows, f.complete}, nil
	}
	if c.bytes.Load() > c.hardLimit {
		return titleSnapshot{f.rows, f.complete}, errTitleCacheFull
	}

	query := datastore.NewQuery("Article").
		FilterField("feed_id", "=", f.feedID).
		Order("-published_at").
		Project("published_at", "title").
		Limit(window)
	if f.next != nil {
		query = query.Start(*f.next)
	}
	rows := make([]cachedTitle, 0, window)
	var bytes int64
	it := client.Run(ctx, query)
	for {
		var row articleTitleProjection
		key, err := it.Next(&row)
		if errors.Is(err, iterator.Done) {
			break
		}
		if err != nil {
			return titleSnapshot{}, fmt.Errorf("failed to read article titles for feed %d: %w", f.feedID, err)
		}
		rows = append(rows, cachedTitle{key.ID, row.PublishedAt, strings.ToLower(row.Title)})
		bytes += int64(len(row.Title)) + cachedTitleOverhead
	}
	if len(rows) < window {
		f.complete = true
	} else {
		next, err := it.Cursor()
		if err != nil {
			return titleSnapshot{}, fmt.Errorf("failed to get title cursor for feed %d: %w", f.feedID, err)
		}
		f.next = &next
	}
	f.rows = append(f.rows, rows...)
	f.bytes.Add(bytes)
	c.bytes.Add(bytes)
	return titleSnapshot{f.rows, f.complete}, nil
}
