package database

import (
	"fmt"
	"slices"
	"sync"
	"testing"
	"time"
)

func TestTitleMatcher(t *testing.T) {
	for _, tt := range []struct {
		query, title string
		want         bool
	}{
		{"static", "A Tiny Static Site", true},
		{"site STATIC", "A Tiny Static Site", true},
		{"static pages", "A Tiny Static Site", false},
		{"ÉTÉ", "Un été chaud", true},
		{"100%", "100 percent", false},
		{"a_b", "axb", false},
		{"  ", "Anything", false},
	} {
		if got := titleMatcher(tt.query)(tt.title); got != tt.want {
			t.Errorf("titleMatcher(%q)(%q) = %v, want %v", tt.query, tt.title, got, tt.want)
		}
	}
}

// articleListFixture has two subscribed feeds and one that is not. Matching
// articles interleave across feeds, and some share a publish time.
type articleListFixture struct {
	userID  int
	starred []int // newest first
	matches []int // titles with "needle", newest first
}

func addArticleListFixture(t *testing.T, db Database, userID int, feedIDs [3]int) articleListFixture {
	t.Helper()
	for _, id := range feedIDs {
		if err := db.SubscribeUserToFeed(userID, id); err != nil {
			t.Fatal(err)
		}
	}
	f := articleListFixture{userID: userID}
	var listed []Article
	// Local time, as the cursor decodes to: SQLite compares times as text, so
	// it orders them only within one time zone.
	base := time.Now().Truncate(time.Hour)
	for i := range 36 {
		title := fmt.Sprintf("Haystack %d", i)
		if i%5 < 2 {
			title = fmt.Sprintf("A Needle in item %d", i)
		}
		a := &Article{
			FeedID: feedIDs[i%3], Title: title, URL: fmt.Sprintf("https://example.com/%d/%d", userID, i),
			// Six articles at a time share a publish time.
			PublishedAt: base.Add(-time.Duration(i/6) * time.Hour), CreatedAt: base,
		}
		if err := db.AddArticle(a); err != nil {
			t.Fatal(err)
		}
		if i%4 == 0 {
			if err := db.ToggleUserArticleStar(userID, a.ID); err != nil {
				t.Fatal(err)
			}
			a.IsStarred = true
		}
		if i%3 != 2 {
			listed = append(listed, *a)
		}
	}
	if err := db.UnsubscribeUserFromFeed(userID, feedIDs[2]); err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(listed, func(a, b Article) int {
		if c := b.PublishedAt.Compare(a.PublishedAt); c != 0 {
			return c
		}
		return b.ID - a.ID
	})
	for _, a := range listed {
		if a.IsStarred {
			f.starred = append(f.starred, a.ID)
		}
		if titleMatcher("needle")(a.Title) {
			f.matches = append(f.matches, a.ID)
		}
	}
	return f
}

// collectPages follows cursors to the end and returns every article.
func collectPages(t *testing.T, limit int, fetch func(cursor string) (*ArticlePaginationResult, error)) []Article {
	t.Helper()
	var all []Article
	cursor := ""
	for range 200 {
		page, err := fetch(cursor)
		if err != nil {
			t.Fatal(err)
		}
		if len(page.Articles) > limit {
			t.Fatalf("page has %d articles, limit %d", len(page.Articles), limit)
		}
		all = append(all, page.Articles...)
		if page.NextCursor == "" {
			return all
		}
		cursor = page.NextCursor
	}
	t.Fatal("cursors never ended")
	return nil
}

func articleIDs(articles []Article) []int {
	ids := make([]int, len(articles))
	for i, a := range articles {
		ids[i] = a.ID
	}
	return ids
}

func checkArticleLists(t *testing.T, db Database, f articleListFixture, otherUserID int) {
	t.Helper()
	for _, limit := range []int{1, 4, 100} {
		starred := collectPages(t, limit, func(c string) (*ArticlePaginationResult, error) {
			return db.GetUserStarredArticlesPaginated(f.userID, limit, c)
		})
		if got := articleIDs(starred); !slices.Equal(got, f.starred) {
			t.Errorf("limit %d: starred = %v, want %v", limit, got, f.starred)
		}
		for _, a := range starred {
			if !a.IsStarred || a.FeedTitle == "" {
				t.Errorf("starred article is missing its star or feed title: %+v", a)
			}
		}
		found := collectPages(t, limit, func(c string) (*ArticlePaginationResult, error) {
			return db.SearchUserArticlesPaginated(f.userID, "NEEDLE item", limit, c)
		})
		if got := articleIDs(found); !slices.Equal(got, f.matches) {
			t.Errorf("limit %d: matches = %v, want %v", limit, got, f.matches)
		}
		for _, a := range found {
			if a.IsStarred != slices.Contains(f.starred, a.ID) {
				t.Errorf("article %d: IsStarred = %v", a.ID, a.IsStarred)
			}
		}
	}

	for name, fetch := range map[string]func(int, string) (*ArticlePaginationResult, error){
		"starred": func(user int, c string) (*ArticlePaginationResult, error) {
			return db.GetUserStarredArticlesPaginated(user, 10, c)
		},
		"search": func(user int, c string) (*ArticlePaginationResult, error) {
			return db.SearchUserArticlesPaginated(user, "needle", 10, c)
		},
	} {
		if page, err := fetch(otherUserID, ""); err != nil || len(page.Articles) != 0 {
			t.Errorf("%s: another user got %+v, %v", name, page, err)
		}
		if _, err := fetch(f.userID, "bogus"); err == nil {
			t.Errorf("%s: no error for an invalid cursor", name)
		}
	}
}

func TestArticleLists(t *testing.T) {
	db := setupTestDB(t)
	defer func() { _ = db.Close() }()
	feeds := [3]int{createTestFeed(t, db).ID, createTestFeed(t, db).ID, createTestFeed(t, db).ID}
	f := addArticleListFixture(t, db, createTestUser(t, db).ID, feeds)
	checkArticleLists(t, db, f, createTestUser(t, db).ID)
}

func TestDatastoreArticleLists(t *testing.T) {
	db := setupTestDatastoreDB(t)
	feeds := [3]int{createDatastoreTestFeed(t, db).ID, createDatastoreTestFeed(t, db).ID, createDatastoreTestFeed(t, db).ID}
	f := addArticleListFixture(t, db, createDatastoreTestUser(t, db).ID, feeds)
	checkArticleLists(t, db, f, createDatastoreTestUser(t, db).ID)

	// Windows smaller than the data: the scan needs several rounds and
	// requests, and must neither skip nor repeat an article, whether each
	// request finds the titles cached or starts over.
	for _, window := range []int{1, 3, 5, 7} {
		for _, limit := range []int{1, 4, 100} {
			for _, cached := range []bool{true, false} {
				db.titles = newTitleCache()
				found := collectPages(t, limit, func(c string) (*ArticlePaginationResult, error) {
					if !cached {
						db.titles = newTitleCache()
					}
					return db.searchUserArticles(f.userID, "needle", limit, c, window)
				})
				if got := articleIDs(found); !slices.Equal(got, f.matches) {
					t.Errorf("window %d, limit %d, cached %v: matches = %v, want %v", window, limit, cached, got, f.matches)
				}
			}
		}
	}
}

// TestDatastoreSearchTitleCache checks that searches share cached titles,
// that concurrent ones agree, and that new articles appear on expiry.
func TestDatastoreSearchTitleCache(t *testing.T) {
	db := setupTestDatastoreDB(t)
	feeds := [3]int{createDatastoreTestFeed(t, db).ID, createDatastoreTestFeed(t, db).ID, createDatastoreTestFeed(t, db).ID}
	f := addArticleListFixture(t, db, createDatastoreTestUser(t, db).ID, feeds)
	search := func(window int) []int {
		page, err := db.searchUserArticles(f.userID, "needle", 100, "", window)
		if err != nil {
			t.Error(err)
			return nil
		}
		return articleIDs(page.Articles)
	}

	var wg sync.WaitGroup
	for range 8 {
		wg.Go(func() {
			if got := search(10); !slices.Equal(got, f.matches) {
				t.Errorf("concurrent search = %v, want %v", got, f.matches)
			}
		})
	}
	wg.Wait()
	// Two feeds of 12 articles each, read once.
	size := func() (titles int, bytes int64) {
		for _, entry := range db.titles.feeds {
			for _, row := range entry.rows {
				titles++
				bytes += int64(len(row.title)) + cachedTitleOverhead
			}
		}
		return titles, bytes
	}
	if titles, bytes := size(); titles != 24 || db.titles.bytes.Load() != bytes {
		t.Errorf("cache holds %d titles and counts %d bytes, want 24 and %d", titles, db.titles.bytes.Load(), bytes)
	}

	added := &Article{FeedID: feeds[0], Title: "Newest needle", URL: "https://example.com/newest", PublishedAt: time.Now().Add(time.Hour), CreatedAt: time.Now()}
	if err := db.AddArticle(added); err != nil {
		t.Fatal(err)
	}
	if got := search(10); !slices.Equal(got, f.matches) {
		t.Errorf("cached search = %v, want %v", got, f.matches)
	}
	for _, entry := range db.titles.feeds {
		entry.expires = time.Now().Add(-time.Second)
	}
	if got, want := search(10), append([]int{added.ID}, f.matches...); !slices.Equal(got, want) {
		t.Errorf("search after expiry = %v, want %v", got, want)
	}
	if titles, bytes := size(); titles != 25 || db.titles.bytes.Load() != bytes {
		t.Errorf("after expiry, cache holds %d titles and counts %d bytes, want 25 and %d", titles, db.titles.bytes.Load(), bytes)
	}

	// Above the soft limit the next search starts over, and still completes.
	db.titles.softLimit = 1
	if got, want := search(10), append([]int{added.ID}, f.matches...); !slices.Equal(got, want) {
		t.Errorf("search above the soft limit = %v, want %v", got, want)
	}
	// At the hard limit it ends early without an error or a cursor, even from
	// a cursor older than everything it could read.
	db.titles.hardLimit = 1
	for _, cursor := range []string{"", encodeSQLiteCursor(1, time.Now().AddDate(-50, 0, 0))} {
		page, err := db.searchUserArticles(f.userID, "needle", 100, cursor, 2)
		if err != nil || page.NextCursor != "" || len(page.Articles) >= len(f.matches) {
			t.Errorf("search at the hard limit from %q = %+v, %v", cursor, page, err)
		}
		if titles, _ := size(); titles > 4 {
			t.Errorf("cache holds %d titles at the hard limit, want at most 4", titles)
		}
	}
}
