package database

import (
	"errors"
	"fmt"
	"testing"
	"time"

	"cloud.google.com/go/datastore"
)

// userArticleWithFeedFields is a UserArticle record as written by a later
// release that also stores the article's feed_id and published_at.
type userArticleWithFeedFields struct {
	UserID      int64     `datastore:"user_id"`
	ArticleID   int64     `datastore:"article_id"`
	IsRead      bool      `datastore:"is_read"`
	IsStarred   bool      `datastore:"is_starred"`
	FeedID      int64     `datastore:"feed_id"`
	PublishedAt time.Time `datastore:"published_at"`
}

func TestUserArticleEntityLoad(t *testing.T) {
	base := []datastore.Property{
		{Name: "user_id", Value: int64(1)},
		{Name: "article_id", Value: int64(2)},
		{Name: "is_read", Value: true},
		{Name: "is_starred", Value: true},
	}
	want := UserArticleEntity{UserID: 1, ArticleID: 2, IsRead: true, IsStarred: true}

	tests := []struct {
		name         string
		extra        []datastore.Property
		wantMismatch bool
	}{
		{name: "current record"},
		{name: "record with feed fields", extra: []datastore.Property{
			{Name: "feed_id", Value: int64(3)},
			{Name: "published_at", Value: time.Now()},
		}},
		{name: "other unknown field", extra: []datastore.Property{
			{Name: "surprise", Value: int64(4)},
		}, wantMismatch: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			var got UserArticleEntity
			err := got.Load(append(append([]datastore.Property{}, tt.extra...), base...))
			var mismatch *datastore.ErrFieldMismatch
			if tt.wantMismatch {
				if !errors.As(err, &mismatch) {
					t.Fatalf("Load error = %v, want ErrFieldMismatch", err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load failed: %v", err)
			}
			if got != want {
				t.Errorf("Load = %+v, want %+v", got, want)
			}
		})
	}
}

// TestDatastoreReadsUserArticleWithFeedFields runs every path that loads
// UserArticle records against records written by a later release, as happens
// after a rollback.
func TestDatastoreReadsUserArticleWithFeedFields(t *testing.T) {
	// setup returns a subscribed user and one article that is read and starred.
	setup := func(t *testing.T) (*DatastoreDB, *User, *Feed, *Article) {
		t.Helper()
		db := setupTestDatastoreDB(t)
		user := createDatastoreTestUser(t, db)
		feed := createDatastoreTestFeed(t, db)
		if err := db.SubscribeUserToFeed(user.ID, feed.ID); err != nil {
			t.Fatalf("SubscribeUserToFeed failed: %v", err)
		}
		article := createDatastoreTestArticle(t, db, feed.ID)

		ctx, cancel := newDatastoreContext()
		defer cancel()
		key := datastore.NameKey("UserArticle", fmt.Sprintf("%d_%d", user.ID, article.ID), nil)
		if _, err := db.client.Put(ctx, key, &userArticleWithFeedFields{
			UserID:      int64(user.ID),
			ArticleID:   int64(article.ID),
			IsRead:      true,
			IsStarred:   true,
			FeedID:      int64(feed.ID),
			PublishedAt: article.PublishedAt,
		}); err != nil {
			t.Fatalf("Put failed: %v", err)
		}
		return db, user, feed, article
	}

	checkArticles := func(t *testing.T, articles []Article, err error) {
		t.Helper()
		if err != nil {
			t.Fatalf("read failed: %v", err)
		}
		if len(articles) != 1 || !articles[0].IsRead || !articles[0].IsStarred {
			t.Errorf("want one read, starred article, got %+v", articles)
		}
	}
	checkStatus := func(t *testing.T, db *DatastoreDB, userID, articleID int, isRead, isStarred bool) {
		t.Helper()
		status, err := db.GetUserArticleStatus(userID, articleID)
		if err != nil {
			t.Fatalf("GetUserArticleStatus failed: %v", err)
		}
		if status.IsRead != isRead || status.IsStarred != isStarred {
			t.Errorf("status = %+v, want read=%v starred=%v", status, isRead, isStarred)
		}
	}

	t.Run("reads", func(t *testing.T) {
		db, user, feed, article := setup(t)

		checkStatus(t, db, user.ID, article.ID, true, true)

		articles, err := db.GetUserArticles(user.ID)
		checkArticles(t, articles, err)
		articles, err = db.GetUserFeedArticles(user.ID, feed.ID)
		checkArticles(t, articles, err)
		page, err := db.GetUserArticlesPaginated(user.ID, 10, "", false)
		if err != nil {
			t.Fatalf("GetUserArticlesPaginated failed: %v", err)
		}
		checkArticles(t, page.Articles, nil)

		counts, err := db.GetUserUnreadCounts(user.ID)
		if err != nil {
			t.Fatalf("GetUserUnreadCounts failed: %v", err)
		}
		if counts[feed.ID] != 0 {
			t.Errorf("unread count = %d, want 0", counts[feed.ID])
		}

		stats, err := db.GetAccountStats(user.ID)
		if err != nil {
			t.Fatalf("GetAccountStats failed: %v", err)
		}
		if fmt.Sprint(stats["total_unread"]) != "0" {
			t.Errorf("total_unread = %v, want 0 (stats %v)", stats["total_unread"], stats)
		}

		history, _, err := db.GetUserArticleHistoryPage(user.ID, "", 10)
		if err != nil {
			t.Fatalf("GetUserArticleHistoryPage failed: %v", err)
		}
		if len(history) != 1 || !history[0].IsRead || !history[0].IsStarred {
			t.Errorf("want one read, starred history record, got %+v", history)
		}
	})

	t.Run("mark unread keeps star", func(t *testing.T) {
		db, user, _, article := setup(t)
		if err := db.MarkUserArticleRead(user.ID, article.ID, false); err != nil {
			t.Fatalf("MarkUserArticleRead failed: %v", err)
		}
		checkStatus(t, db, user.ID, article.ID, false, true)
	})

	t.Run("toggle star keeps read", func(t *testing.T) {
		db, user, _, article := setup(t)
		if err := db.ToggleUserArticleStar(user.ID, article.ID); err != nil {
			t.Fatalf("ToggleUserArticleStar failed: %v", err)
		}
		checkStatus(t, db, user.ID, article.ID, true, false)
	})

	t.Run("mark all read skips read record", func(t *testing.T) {
		db, user, _, article := setup(t)
		marked, err := db.MarkAllUserArticlesRead(user.ID)
		if err != nil {
			t.Fatalf("MarkAllUserArticlesRead failed: %v", err)
		}
		if marked != 0 {
			t.Errorf("marked %d articles, want 0", marked)
		}
		checkStatus(t, db, user.ID, article.ID, true, true)
	})
}
