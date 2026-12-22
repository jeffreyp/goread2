package database

import (
	"fmt"
	"slices"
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
	// requests, and must neither skip nor repeat an article.
	for _, window := range []int{3, 5, 7} {
		for _, limit := range []int{1, 4, 100} {
			found := collectPages(t, limit, func(c string) (*ArticlePaginationResult, error) {
				return db.searchUserArticles(f.userID, "needle", limit, c, window)
			})
			if got := articleIDs(found); !slices.Equal(got, f.matches) {
				t.Errorf("window %d, limit %d: matches = %v, want %v", window, limit, got, f.matches)
			}
		}
	}
	// A window that one publish time fills cannot be read completely, but
	// the scan must still end without repeating an article.
	found := articleIDs(collectPages(t, 4, func(c string) (*ArticlePaginationResult, error) {
		return db.searchUserArticles(f.userID, "needle", 4, c, 1)
	}))
	unique := slices.Clone(found)
	slices.Sort(unique)
	if len(slices.Compact(unique)) != len(found) {
		t.Errorf("repeated articles: %v", found)
	}
}
