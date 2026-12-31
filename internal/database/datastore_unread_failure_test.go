package database

import (
	"context"
	"fmt"
	"os"
	"sync/atomic"
	"testing"
	"time"

	"cloud.google.com/go/datastore"
	"cloud.google.com/go/datastore/apiv1/datastorepb"
	"google.golang.org/api/option"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/status"
)

// TestDatastoreUnreadCountsFailWhenStatusesUnreadable checks that a failed read
// of UserArticle records is an error, not a count with every article unread.
func TestDatastoreUnreadCountsFailWhenStatusesUnreadable(t *testing.T) {
	setup := func(t *testing.T, opts ...option.ClientOption) (*DatastoreDB, *User, *Feed, *Article) {
		t.Helper()
		db := setupTestDatastoreDB(t)
		if len(opts) > 0 {
			client, err := datastore.NewClient(context.Background(), db.projectID, opts...)
			if err != nil {
				t.Fatalf("NewClient failed: %v", err)
			}
			_ = db.client.Close()
			db.client = client
		}
		user := createDatastoreTestUser(t, db)
		feed := createDatastoreTestFeed(t, db)
		if err := db.SubscribeUserToFeed(user.ID, feed.ID); err != nil {
			t.Fatalf("SubscribeUserToFeed failed: %v", err)
		}
		article := createDatastoreTestArticle(t, db, feed.ID)
		createDatastoreTestArticle(t, db, feed.ID)
		if err := db.MarkUserArticleRead(user.ID, article.ID, true); err != nil {
			t.Fatalf("MarkUserArticleRead failed: %v", err)
		}
		return db, user, feed, article
	}

	checkFails := func(t *testing.T, db *DatastoreDB, userID int) {
		t.Helper()
		if counts, err := db.GetUserUnreadCounts(userID); err == nil {
			t.Errorf("GetUserUnreadCounts = %v, want an error", counts)
		}
		if stats, err := db.GetAccountStats(userID); err == nil {
			t.Errorf("GetAccountStats = %v, want an error", stats)
		}
	}

	t.Run("lookup fails", func(t *testing.T) {
		if os.Getenv("DATASTORE_EMULATOR_HOST") == "" {
			t.Skip("Datastore emulator not available")
		}
		var failing atomic.Bool
		interceptor := func(ctx context.Context, method string, req, reply any, cc *grpc.ClientConn, invoker grpc.UnaryInvoker, opts ...grpc.CallOption) error {
			if lookup, ok := req.(*datastorepb.LookupRequest); ok && failing.Load() {
				for _, key := range lookup.Keys {
					if path := key.GetPath(); len(path) > 0 && path[0].GetKind() == "UserArticle" {
						return status.Error(codes.PermissionDenied, "injected failure")
					}
				}
			}
			return invoker(ctx, method, req, reply, cc, opts...)
		}
		db, user, feed, _ := setup(t, option.WithGRPCDialOption(grpc.WithUnaryInterceptor(interceptor)))

		failing.Store(true)
		checkFails(t, db, user.ID)

		failing.Store(false)
		counts, err := db.GetUserUnreadCounts(user.ID)
		if err != nil || counts[feed.ID] != 1 {
			t.Errorf("after recovery: counts = %v, err = %v, want 1 unread", counts, err)
		}
	})

	t.Run("one record is unreadable", func(t *testing.T) {
		db, user, _, article := setup(t)
		ctx, cancel := newDatastoreContext()
		defer cancel()
		key := datastore.NameKey("UserArticle", fmt.Sprintf("%d_%d", user.ID, article.ID), nil)
		if _, err := db.client.Put(ctx, key, &struct {
			IsRead   bool      `datastore:"is_read"`
			Surprise time.Time `datastore:"surprise"`
		}{IsRead: true, Surprise: time.Now()}); err != nil {
			t.Fatalf("Put failed: %v", err)
		}
		checkFails(t, db, user.ID)
	})
}
