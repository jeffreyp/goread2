# API Reference

Reference for GoRead2's REST API endpoints, for developers integrating with or extending the application.

## Table of Contents

- [Overview](#overview)
- [Authenticating Requests](#authenticating-requests)
- [Authentication Endpoints](#authentication-endpoints)
- [Feed Endpoints](#feed-endpoints)
- [Article Endpoints](#article-endpoints)
- [Subscription Endpoints](#subscription-endpoints)
- [Account Endpoints](#account-endpoints)
- [Webhook Endpoints](#webhook-endpoints)
- [Admin Endpoints](#admin-endpoints)
- [Error Handling](#error-handling)
- [Rate Limiting](#rate-limiting)
- [CORS Policy](#cors-policy)
- [API Versioning](#api-versioning)
- [Other Routes](#other-routes)
- [Related Documentation](#related-documentation)

## Overview

GoRead2 provides a REST API for managing feeds, articles, and subscriptions. Endpoints under `/api` and `/admin` require a session cookie obtained through Google OAuth. `/auth/login`, `/auth/callback`, and `/auth/token` are public, and `POST /webhooks/stripe` authenticates by signature.

**Base URL**: `http://localhost:8080` in development, or the deployed application domain in production

**Cookie name**: the session cookie is named `session_id_local` in local development and `session_id` in production, so that both can be used from one browser. Examples below use `session_id`.

**CSRF protection**: every POST, PUT, and DELETE under `/api` and `/admin`, and `POST /auth/logout`, requires a valid token in the `X-CSRF-Token` header. A missing or invalid token returns `403 Forbidden`.

**Rate limits**: see [Rate Limiting](#rate-limiting).

## Authenticating Requests

Sign-in requires a browser, because it goes through Google's consent screen. A script therefore reuses the session cookie of a signed-in browser. To call the API with curl, copy the cookie's value from the browser's developer tools, fetch the CSRF token, and send both:

```bash
SESSION="session-cookie-value"
CSRF=$(curl -s -H "Cookie: session_id=$SESSION" "http://localhost:8080/auth/me" | jq -r .csrf_token)

curl -X POST "http://localhost:8080/api/feeds" \
  -H "Cookie: session_id=$SESSION" \
  -H "X-CSRF-Token: $CSRF" \
  -H "Content-Type: application/json" \
  -d '{"url": "https://example.com/feed.xml"}'
```

Browser code on the same origin sends the cookie automatically and adds the header itself:

```javascript
const { csrf_token } = await (await fetch('/auth/me')).json();

const response = await fetch('/api/feeds', {
  method: 'POST',
  headers: {
    'Content-Type': 'application/json',
    'X-CSRF-Token': csrf_token
  },
  body: JSON.stringify({ url: 'https://example.com/feed.xml' })
});
```

The iOS and macOS apps obtain their session through `POST /auth/token`. See [authentication.md](authentication.md#native-client-flow-ios-and-macos).

## Authentication Endpoints

### OAuth Flow

#### `GET /auth/login`
Initiate Google OAuth authentication flow.

**Parameters**:
- `client` (query, optional) - `ios` or `macos` marks the flow as a native app login; the callback then hands off to the app instead of the web frontend (see `POST /auth/token`)

**Response**: JSON containing `auth_url`, the Google OAuth consent URL. With `client=ios` or `client=macos`, a `302` redirect to the consent URL instead, since native clients open this endpoint as a top-level navigation inside ASWebAuthenticationSession.

**Example**:
```bash
curl "http://localhost:8080/auth/login"
```

#### `GET /auth/callback`
OAuth callback handler (configured in Google Cloud Console).

**Parameters**:
- `code` (query) - Authorization code from Google
- `state` (query) - CSRF protection state parameter

**Response**: Redirects to the main application with a session cookie. For flows started with `client=ios` or `client=macos`, redirects to `goread2://auth?code=<one-time-code>` instead, without setting a session cookie; the app exchanges the code via `POST /auth/token`. Native-flow failures redirect to `goread2://auth?error=<message>` so the in-app auth sheet dismisses.

**Error Responses**:
- `400 Bad Request` - Invalid, expired, or already-used `state`, or a missing `code`
- `403 Forbidden` - The Google account has a GoRead2 account with a deletion in flight (see [privacy.md](privacy.md#account-deletion))
- `500 Internal Server Error` - The code exchange, user-info lookup, or session creation failed

#### `POST /auth/token`
Exchange a one-time code from the native app OAuth callback for the session token. Codes are single-use and expire after 2 minutes. This endpoint keeps session tokens out of the `goread2://` callback URL, where they could leak into device logs.

**Request**:
```json
{
  "code": "one-time-code-from-callback"
}
```

**Response**:
```json
{
  "session_token": "session-token-value",
  "cookie_name": "session_id",
  "expires_at": "2026-07-20T12:00:00Z"
}
```

The client stores `session_token` as a cookie named `cookie_name`; subsequent requests then authenticate exactly like browser requests.

**Errors**: `400` if `code` is missing, `401` if the code is invalid, expired, or already used.

#### `POST /auth/logout`
Logout and clear session.

**Response**:
```json
{
  "message": "Logged out successfully"
}
```

**Example**:
```bash
curl -X POST "http://localhost:8080/auth/logout" \
  -H "Cookie: session_id=your-session-cookie" \
  -H "X-CSRF-Token: your-csrf-token"
```

#### `GET /auth/me`
Get current authenticated user information and CSRF token.

**Response**:
```json
{
  "user": {
    "id": 1,
    "email": "user@example.com",
    "name": "John Doe",
    "avatar": "https://lh3.googleusercontent.com/...",
    "created_at": "2023-01-01T00:00:00Z",
    "max_articles_on_feed_add": 100
  },
  "csrf_token": "your-csrf-token-here"
}
```

Returns `401 Unauthorized` without a valid session.

**Example**:
```bash
curl "http://localhost:8080/auth/me" \
  -H "Cookie: session_id=your-session-cookie"
```

## Feed Endpoints

All feed endpoints are user-specific and require authentication.

### `GET /api/feeds`
List user's subscribed feeds.

**Response**:
```json
[
  {
    "id": 1,
    "title": "Example Blog",
    "url": "https://example.com/feed.xml",
    "description": "An example RSS feed",
    "created_at": "2023-01-01T00:00:00Z",
    "updated_at": "2023-01-01T00:00:00Z",
    "last_fetch": "2023-01-01T12:00:00Z",
    "last_checked": "2023-01-01T12:00:00Z",
    "last_had_new_content": "2023-01-01T12:00:00Z",
    "average_update_interval": 86400,
    "etag": "",
    "last_modified": ""
  }
]
```

`last_had_new_content` is the last time a fetch found new articles, including the first fetch when the feed was added. It is `0001-01-01T00:00:00Z` for a feed that has never had any.

**Example**:
```bash
curl "http://localhost:8080/api/feeds" \
  -H "Cookie: session_id=your-session-cookie"
```

### `POST /api/feeds`
Subscribe user to a new feed.

**Headers**:
- `X-CSRF-Token` (required) - CSRF token from `/auth/me`

**Request Body**:
```json
{
  "url": "https://example.com/feed.xml"
}
```

**Response** (201 Created):
```json
{
  "id": 2,
  "title": "New Feed",
  "url": "https://example.com/feed.xml",
  "description": "Feed description",
  "created_at": "2023-01-01T00:00:00Z",
  "updated_at": "2023-01-01T00:00:00Z",
  "last_fetch": "2023-01-01T00:00:00Z",
  "last_checked": "2023-01-01T00:00:00Z",
  "last_had_new_content": "2023-01-01T00:00:00Z",
  "average_update_interval": 0,
  "etag": "",
  "last_modified": ""
}
```

**Error Responses**:
- `400 Bad Request` - Invalid URL format, SSRF-blocked URL, or an unparseable body
- `402 Payment Required` - Feed limit reached or trial expired, in the format described under [Subscription-Specific Errors](#subscription-specific-errors)
- `403 Forbidden` - Invalid or missing CSRF token
- `404 Not Found` - No RSS/Atom feeds found at the URL
- `408 Request Timeout` - Feed discovery/fetch exceeded timeout (15 seconds)
- `422 Unprocessable Entity` - Invalid feed format or XML parsing error
- `502 Bad Gateway` - Network error (DNS failure, connection error, HTTP error status)
- `500 Internal Server Error` - Database error or unexpected server error

**Error Response Format**:
```json
{
  "error_code": "feed_not_found",
  "error": "No RSS/Atom feeds found on this website. Try entering a direct feed URL instead, or check if the site provides feeds.",
  "details": "additional technical details (optional)"
}
```

**Error Codes**:
- `invalid_url` - Malformed URL (400)
- `ssrf_blocked` - URL blocked by SSRF protection (400)
- `feed_not_found` - No feeds discovered (404)
- `feed_timeout` - Request timed out (408)
- `invalid_feed_format` - Invalid XML or unsupported format (422)
- `network_error` - DNS, connection, or HTTP errors (502)
- `database_error` - Database operation failed (500)
- `unknown_error` - Any other failure (500)

**Example**:
```bash
curl -X POST "http://localhost:8080/api/feeds" \
  -H "Cookie: session_id=your-session-cookie" \
  -H "X-CSRF-Token: your-csrf-token" \
  -H "Content-Type: application/json" \
  -d '{"url": "https://example.com/feed.xml"}'
```

### `DELETE /api/feeds/:id`
Unsubscribe user from a feed.

**Parameters**:
- `id` (path) - Feed ID

**Response**:
```json
{
  "message": "Feed removed from your subscriptions successfully"
}
```

**Error Responses**:
- `400 Bad Request` - Invalid feed ID
- `500 Internal Server Error` - Database error

Unsubscribing from a feed ID with no active subscription returns the same success response.

**Example**:
```bash
curl -X DELETE "http://localhost:8080/api/feeds/1" \
  -H "Cookie: session_id=your-session-cookie" \
  -H "X-CSRF-Token: your-csrf-token"
```

### `POST /api/feeds/refresh`
Refresh the caller's subscribed feeds now, and respond when the refresh finishes. Feeds that are not yet due for a check, by the same schedule the periodic refresh uses, are skipped. Other users' feeds are refreshed only by the scheduled refresh.

**Errors**:
- `429 Too Many Requests` - More than 3 refreshes in quick succession (refills at 1 every 30 seconds, per user)

**Response**:
```json
{
  "message": "Feeds refreshed successfully"
}
```

**Example**:
```bash
curl -X POST "http://localhost:8080/api/feeds/refresh" \
  -H "Cookie: session_id=your-session-cookie" \
  -H "X-CSRF-Token: your-csrf-token"
```

### `GET /api/feeds/unread-counts`
Get unread article counts for all user's feeds.

**Response**:
```json
{
  "1": 5,
  "2": 12,
  "3": 0
}
```

Keys are feed IDs, and values are unread article counts. Only articles published in the last 90 days are counted.

**Error Responses**:
- `500 Internal Server Error` - The counts could not be read. The server returns this rather than a partial count, so a client can keep the last count it has

**Example**:
```bash
curl "http://localhost:8080/api/feeds/unread-counts" \
  -H "Cookie: session_id=your-session-cookie"
```

### `POST /api/feeds/import`
Import feeds from OPML file.

**Headers**:
- `X-CSRF-Token` (required) - CSRF token from `/auth/me`

**Request**: Multipart form data with OPML file

**Parameters**:
- `opml` (file) - OPML file (max 10MB)

**Response**:
```json
{
  "message": "OPML imported successfully",
  "imported_count": 15
}
```

**Error Responses**:
- `400 Bad Request` - No file provided, file too large, file not readable as OPML, or more than 50 levels of nesting or 50,000 elements
- `402 Payment Required` - Import would exceed the feed limit, or the trial has expired. A limit response includes `imported_count`, the number of feeds added before the limit
- `403 Forbidden` - Invalid or missing CSRF token
- `500 Internal Server Error` - The import failed on the server

**Example**:
```bash
curl -X POST "http://localhost:8080/api/feeds/import" \
  -H "Cookie: session_id=your-session-cookie" \
  -H "X-CSRF-Token: your-csrf-token" \
  -F "opml=@subscriptions.opml"
```

### `GET /api/feeds/export`
Export user's feeds to OPML format.

**Response**: OPML XML file download

**Headers**:
- `Content-Type: application/xml; charset=utf-8`
- `Content-Disposition: attachment; filename=goread2-subscriptions.opml`

**Response Body** (OPML XML):
```xml
<?xml version="1.0" encoding="UTF-8"?>
<opml version="2.0">
  <head>
    <title>GoRead2 Subscriptions</title>
  </head>
  <body>
    <outline type="rss" text="Feed Title" title="Feed Title"
             xmlUrl="https://example.com/feed.xml"
             htmlUrl="https://example.com/feed.xml"/>
    <!-- More feeds... -->
  </body>
</opml>
```

**Error Responses**:
- `401 Unauthorized` - Not authenticated
- `500 Internal Server Error` - Export generation failed

**Example**:
```bash
curl "http://localhost:8080/api/feeds/export" \
  -H "Cookie: session_id=your-session-cookie" \
  -o subscriptions.opml
```

## Article Endpoints

### `GET /api/articles/:id`
Get a single article by ID.

**Parameters**:
- `id` (path) - Article ID

**Response**: `200 OK` with the article object (same shape as items in the `articles` array below), `400 Bad Request` for a non-numeric ID, `404 Not Found` if the article doesn't exist.

**Example**:
```bash
curl "http://localhost:8080/api/articles/1" \
  -H "Cookie: session_id=your-session-cookie"
```

### `GET /api/articles/starred`
List the user's starred articles from subscribed feeds.

**Parameters**: `limit` and `cursor`, as for [`GET /api/feeds/:id/articles`](#get-apifeedsidarticles).

**Response**: `200 OK` with the same shape and order as `GET /api/feeds/:id/articles`. On Datastore, an account with more than 2,000 starred articles gets only 2,000 of them.

### `POST /api/articles/search`
Search article titles in subscribed feeds. The request changes nothing. It is a `POST`, and so needs a CSRF token, to keep search terms out of request logs, which record URLs.

**Parameters**: `limit` and `cursor` in the query string, as for [`GET /api/feeds/:id/articles`](#get-apifeedsidarticles).

**Request Body**:
```json
{
  "query": "static site"
}
```

An article matches when its title contains every word of `query`, in any order and ignoring case. `query` can have up to 200 characters.

**Response**: `200 OK` with the same shape and order as `GET /api/feeds/:id/articles`, or `400 Bad Request` for an empty or overlong query. A search reads titles for a limited time per request, so a page can have fewer than `limit` articles, or none, and still have a `next_cursor`. The results are complete only when `next_cursor` is empty. A new article can take up to five minutes to appear in search.

**Example**:
```bash
curl -X POST "http://localhost:8080/api/articles/search?limit=50" \
  -H "Cookie: session_id=your-session-cookie" \
  -H "X-CSRF-Token: your-csrf-token" \
  -H "Content-Type: application/json" \
  -d '{"query": "static site"}'
```

### `GET /api/feeds/:id/articles`
Get articles for a specific feed.

**Parameters**:
- `id` (path) - Feed ID or "all" for all feeds
- `limit` (query, optional) - Number of articles per page (default: 50, max: 100; out-of-range or non-numeric values silently fall back to the default rather than erroring)
- `cursor` (query, optional) - Pagination cursor from previous response (omit for first page)
- `unread_only` (query, optional) - Filter to unread articles only (`true`, `1`, or omit)

**Response**:
```json
{
  "articles": [
    {
      "id": 1,
      "feed_id": 1,
      "feed_title": "Example Blog",
      "title": "Article Title",
      "url": "https://example.com/article1",
      "content": "",
      "description": "Article summary",
      "author": "John Author",
      "published_at": "2023-01-01T10:00:00Z",
      "created_at": "2023-01-01T10:30:00Z",
      "is_read": false,
      "is_starred": false
    }
  ],
  "next_cursor": "1672570800000000000_1"
}
```

**Pagination**:
- Uses cursor-based pagination for efficient querying
- `next_cursor` will be empty ("") when there are no more results
- To get next page, include `cursor` parameter with the `next_cursor` value from previous response
- Cursors are opaque strings - don't parse or modify them

**Special Cases**:
- Use `id=all` to get articles from all subscribed feeds (supports pagination)
- Use `id={feed_id}` to get articles from a specific feed (also supports pagination, same response shape)
- Articles are ordered by `published_at` DESC, then `id` DESC for deterministic ordering
- `is_read` and `is_starred` are user-specific
- `content` is always empty in list responses; fetch it with [`GET /api/articles/:id`](#get-apiarticlesid)

**Example**:
```bash
# Get first page from a specific feed
curl "http://localhost:8080/api/feeds/1/articles?limit=50" \
  -H "Cookie: session_id=your-session-cookie"

# Get first page from all feeds
curl "http://localhost:8080/api/feeds/all/articles?limit=50" \
  -H "Cookie: session_id=your-session-cookie"

# Get next page using cursor from previous response
curl "http://localhost:8080/api/feeds/all/articles?limit=50&cursor=1672570800000000000_1" \
  -H "Cookie: session_id=your-session-cookie"

# Get unread articles only
curl "http://localhost:8080/api/feeds/all/articles?unread_only=true&limit=50" \
  -H "Cookie: session_id=your-session-cookie"
```

### `POST /api/articles/:id/read`
Mark article as read or unread for current user.

**Parameters**:
- `id` (path) - Article ID

**Request Body**:
```json
{
  "is_read": true
}
```

**Response**:
```json
{
  "message": "Article updated successfully"
}
```

**Error Responses**:
- `403 Forbidden` - The current user is not subscribed to this article's feed

**Example**:
```bash
# Mark as read
curl -X POST "http://localhost:8080/api/articles/1/read" \
  -H "Cookie: session_id=your-session-cookie" \
  -H "X-CSRF-Token: your-csrf-token" \
  -H "Content-Type: application/json" \
  -d '{"is_read": true}'

# Mark as unread
curl -X POST "http://localhost:8080/api/articles/1/read" \
  -H "Cookie: session_id=your-session-cookie" \
  -H "X-CSRF-Token: your-csrf-token" \
  -H "Content-Type: application/json" \
  -d '{"is_read": false}'
```

### `POST /api/articles/:id/star`
Toggle star status for article.

**Parameters**:
- `id` (path) - Article ID

**Response**:
```json
{
  "message": "Article starred status toggled"
}
```

**Error Responses**:
- `403 Forbidden` - The current user is not subscribed to this article's feed

**Example**:
```bash
curl -X POST "http://localhost:8080/api/articles/1/star" \
  -H "Cookie: session_id=your-session-cookie" \
  -H "X-CSRF-Token: your-csrf-token"
```

### `POST /api/articles/mark-all-read`
Mark all articles as read for the current user.

**Headers**:
- `X-CSRF-Token` (required) - CSRF token from `/auth/me`

**Response**:
```json
{
  "message": "All articles marked as read",
  "articles_count": 42
}
```

**Description**:
This endpoint marks all articles across all subscribed feeds as read for the authenticated user. Starred articles stay starred. The response includes the total count of articles that were marked as read.

**Error Responses**:
- `401 Unauthorized` - Not authenticated
- `403 Forbidden` - Invalid or missing CSRF token
- `500 Internal Server Error` - Database error

**Example**:
```bash
curl -X POST "http://localhost:8080/api/articles/mark-all-read" \
  -H "Cookie: session_id=your-session-cookie" \
  -H "X-CSRF-Token: your-csrf-token"
```

The web app's `a` keyboard shortcut calls this endpoint.

## Subscription Endpoints

`GET /api/subscription` is always available. The other endpoints in this section are registered only when `SUBSCRIPTION_ENABLED=true`, and return `404 Not Found` otherwise.

### `GET /api/subscription`
Get the user's subscription information and limits.

**Response**:
```json
{
  "status": "trial",
  "subscription_id": "",
  "trial_ends_at": "2023-02-01T00:00:00Z",
  "last_payment_date": "0001-01-01T00:00:00Z",
  "current_feeds": 15,
  "feed_limit": 20,
  "can_add_feeds": true,
  "is_active": true,
  "trial_days_remaining": 25
}
```

**Fields**:
- `feed_limit` is `-1` when feeds are unlimited
- `last_payment_date` is Go's zero time, shown above in UTC, if no payment has been recorded
- `next_billing_date` is included only when a next billing date is known
- `trial_days_remaining` is included only for accounts in the `trial` state with days remaining

**Status Values**:
- `trial` - Free trial period
- `active` - Paid subscription
- `past_due`, `unpaid` - Stripe could not collect a payment
- `cancelled` - Cancelled subscription
- `expired` - Expired subscription
- `free_months` - Granted free months, without an active paid subscription
- `admin` - Admin with an active subscription
- `admin_trial` - Admin without an active subscription
- `unlimited` - `SUBSCRIPTION_ENABLED` is off; `feed_limit` is `-1` and `can_add_feeds` is `true` for every user

**Example**:
```bash
curl "http://localhost:8080/api/subscription" \
  -H "Cookie: session_id=your-session-cookie"
```

### `POST /api/subscription/checkout`
Create a Stripe checkout session for a subscription.

**Response**:
```json
{
  "session_id": "cs_test_...",
  "session_url": "https://checkout.stripe.com/c/pay/cs_test_..."
}
```

**Error Responses**:
- `409 Conflict` - The user already has an active subscription
- `500 Internal Server Error` - The session could not be created

**Example**:
```bash
curl -X POST "http://localhost:8080/api/subscription/checkout" \
  -H "Cookie: session_id=your-session-cookie" \
  -H "X-CSRF-Token: your-csrf-token"
```

### `POST /api/subscription/portal`
Create Stripe customer portal session for billing management.

**Response**:
```json
{
  "portal_url": "https://billing.stripe.com/p/session/test_..."
}
```

**Example**:
```bash
curl -X POST "http://localhost:8080/api/subscription/portal" \
  -H "Cookie: session_id=your-session-cookie" \
  -H "X-CSRF-Token: your-csrf-token"
```

### `GET /api/stripe/config`
Get Stripe configuration for frontend.

**Response**:
```json
{
  "publishable_key": "pk_test_..."
}
```

**Example**:
```bash
curl "http://localhost:8080/api/stripe/config" \
  -H "Cookie: session_id=your-session-cookie"
```

## Account Endpoints

### `GET /api/account/stats`
Get detailed account statistics.

**Response**:
```json
{
  "total_feeds": 25,
  "total_articles": 1250,
  "total_unread": 45,
  "active_feeds": 18,
  "subscription_info": {
    "status": "active",
    "feed_limit": -1
  },
  "feeds": []
}
```

`subscription_info` has the shape returned by [`GET /api/subscription`](#get-apisubscription), shortened above. `feeds` has the shape returned by [`GET /api/feeds`](#get-apifeeds). `total_unread` and `active_feeds` count only articles published in the last 90 days.

**Example**:
```bash
curl "http://localhost:8080/api/account/stats" \
  -H "Cookie: session_id=your-session-cookie"
```

### `PUT /api/account/max-articles`
Update the maximum number of articles to import when adding a new feed.

**Request Body**:
```json
{
  "max_articles": 100
}
```

**Parameters**:
- `max_articles` (integer, required) - Maximum articles to import (0-10000, where 0 = unlimited)

**Response**:
```json
{
  "message": "Setting updated successfully",
  "max_articles": 100
}
```

**Example**:
```bash
curl -X PUT "http://localhost:8080/api/account/max-articles" \
  -H "Cookie: session_id=your-session-cookie" \
  -H "X-CSRF-Token: your-csrf-token" \
  -H "Content-Type: application/json" \
  -d '{"max_articles": 250}'
```

**Error Responses**:
- `400 Bad Request` - Invalid max_articles value (outside 0-10000 range)
- `401 Unauthorized` - Not authenticated
- `500 Internal Server Error` - Database error

### `GET /api/account/export`
Download all personal data GoRead2 stores for the current user, as a single JSON file, so that users can see and keep a copy of their data. The account page links to it under "Your Data", as does the Settings screen of the iOS and macOS apps.

**Headers**:
- `Content-Type: application/json; charset=utf-8`
- `Content-Disposition: attachment; filename=goread2-data-<YYYY-MM-DD>.json`

**Response Body**:
```json
{
  "exported_at": "2026-10-16T12:00:00Z",
  "account": {
    "id": 1,
    "google_id": "1234567890",
    "email": "user@example.com",
    "name": "John Doe",
    "avatar": "https://lh3.googleusercontent.com/...",
    "created_at": "2025-01-01T00:00:00Z",
    "subscription_status": "active",
    "subscription_id": "sub_...",
    "trial_ends_at": "2025-01-31T00:00:00Z",
    "last_payment_date": "2026-10-01T00:00:00Z",
    "next_billing_date": "2026-11-01T00:00:00Z",
    "is_admin": false,
    "free_months_remaining": 0,
    "max_articles_on_feed_add": 100
  },
  "last_seen_at": "2026-10-15T18:30:00Z",
  "feeds": [
    {"id": 1, "title": "Example Blog", "url": "https://example.com/feed.xml"}
  ],
  "sessions": [
    {"created_at": "2026-10-10T08:00:00Z", "expires_at": "2026-10-23T08:00:00Z"}
  ],
  "audit_log": [
    {
      "timestamp": "2026-03-01T00:00:00Z",
      "role": "subject",
      "operation_type": "grant_free_months",
      "details": "{\"months_granted\":3}",
      "result": "success"
    }
  ],
  "articles": [
    {
      "article_id": 42,
      "feed_id": 1,
      "title": "Article Title",
      "url": "https://example.com/article",
      "published_at": "2026-10-01T09:00:00Z",
      "is_read": true,
      "is_starred": false
    }
  ]
}
```

**Fields**:
- `last_seen_at` is when the account was last active, recorded at most once a day for the data retention policy; omitted if never recorded
- `sessions` omits session IDs, which are live credentials
- `audit_log` lists admin actions where the user was the target (`"role": "subject"`) or the admin who acted (`"role": "actor"`), newest first. It omits the other party's email and IP address.
- `articles` lists every article with a stored read or starred state. An article that no longer exists keeps its `article_id`, `is_read`, and `is_starred` fields and omits the rest.

The `articles` array is streamed page by page after the response headers are sent. If the server fails partway through, the response ends early and the file is not valid JSON, so a parse failure means the export is incomplete.

**Error Responses**:
- `401 Unauthorized` - Not authenticated
- `429 Too Many Requests` - More than 3 exports in quick succession (refills at 1 per minute)
- `500 Internal Server Error` - Export generation failed before any data was sent

**Example**:
```bash
curl "http://localhost:8080/api/account/export" \
  -H "Cookie: session_id=your-session-cookie" \
  -o goread2-data.json
```

### `DELETE /api/account`
Permanently delete the current user's account and data. See [privacy.md](privacy.md#account-deletion) for what is deleted, in what order, and what is retained.

**Headers**:
- `X-CSRF-Token` (required) - CSRF token from `/auth/me`

**Request Body**:
```json
{
  "confirm_email": "user@example.com"
}
```

**Parameters**:
- `confirm_email` (string, required) - must match the account's email address, ignoring case and surrounding whitespace

**Response**: every session for the account is revoked and the session cookie is cleared before responding.
- `202 Accepted` - In production, the deletion is queued as a Cloud Task: `{"message": "Account deletion started"}`
- `200 OK` - Without Cloud Tasks (local development), the deletion has already run: `{"message": "Account deleted"}`

**Error Responses**:
- `400 Bad Request` - Missing or mismatched `confirm_email`, or an unparseable body
- `401 Unauthorized` - Not authenticated
- `403 Forbidden` - Invalid or missing CSRF token
- `500 Internal Server Error` - The deletion could not be queued (the account and sessions are unchanged), or the in-process deletion failed partway (the account remains and can be deleted again after signing in)

**Example**:
```bash
curl -X DELETE "http://localhost:8080/api/account" \
  -H "Cookie: session_id=your-session-cookie" \
  -H "X-CSRF-Token: your-csrf-token" \
  -H "Content-Type: application/json" \
  -d '{"confirm_email": "user@example.com"}'
```

## Webhook Endpoints

### `POST /webhooks/stripe`
Stripe webhook endpoint for subscription events.

**Headers**:
- `Stripe-Signature` - Webhook signature for verification

**Events Handled**:
- `checkout.session.completed`
- `customer.subscription.created`
- `customer.subscription.updated`
- `customer.subscription.deleted`

**Response**:
```json
{
  "received": true
}
```

**Note**: This endpoint is called by Stripe, not for direct API usage.

## Admin Endpoints

All `/admin/*` endpoints require an authenticated admin session. See [admin.md](admin.md) for the equivalent CLI commands.

- `GET /admin/users` - Returns `501 Not Implemented` with a note to use the CLI instead
- `GET /admin/users/:email` - Get a user's account and subscription info
- `POST /admin/users/:email/admin` - Set a user's admin status (`{"is_admin": true|false}`); returns `403` when an admin attempts to remove their own admin privileges
- `POST /admin/users/:email/free-months` - Grant free subscription months (`{"months": N}`)
- `GET /admin/stats` - Usage statistics: signups, active users, subscription states, trial-to-paid conversion, and feeds per user; see [admin.md](admin.md#usage-statistics) for definitions and response format
- `GET /admin/audit-logs` - Query the admin action audit log (`limit`, `offset`, `admin_user_id`, `target_user_id`, `operation_type` query params); see [admin.md](admin.md#audit-logging) for response format

## Error Handling

### Standard Error Response

```json
{
  "error": "Error message describing what went wrong"
}
```

A 401 or 403 from the authentication middleware also includes `request_id`, which correlates the failure with the server logs. `POST /api/feeds` adds `error_code` and `details`, as described under that endpoint.

### HTTP Status Codes

- `200 OK` - Success
- `201 Created` - Resource created successfully
- `202 Accepted` - Work queued, as with `DELETE /api/account`
- `400 Bad Request` - Invalid request data
- `401 Unauthorized` - Authentication required
- `402 Payment Required` - Subscription required
- `403 Forbidden` - Access denied, or a missing or invalid CSRF token
- `404 Not Found` - Resource not found
- `408 Request Timeout` - Feed fetch timed out
- `409 Conflict` - The user already has an active subscription
- `422 Unprocessable Entity` - Invalid feed format
- `429 Too Many Requests` - Rate limit exceeded
- `500 Internal Server Error` - Server error
- `501 Not Implemented` - `GET /admin/users` only
- `502 Bad Gateway` - The feed's server could not be reached

### Subscription-Specific Errors

When feed limits are reached:

```json
{
  "error": "You've reached the limit of 20 feeds for free users. Upgrade to Pro for unlimited feeds.",
  "limit_reached": true,
  "current_limit": 20
}
```

When trial has expired:

```json
{
  "error": "Your 30-day free trial has expired. Subscribe to add more feeds.",
  "trial_expired": true
}
```

## Rate Limiting

Rate limiting is enforced per IP address, except where noted:

- **Authentication endpoints** (`/auth/*`): 10 requests/second (burst: 20)
- **API endpoints** (`/api/*`): 30 requests/second (burst: 50)
- **Webhook endpoint**: 5 requests/second (burst: 10)
- **Data export** (`GET /api/account/export`): 1 request/minute (burst: 3), in addition to the API limit
- **Manual feed refresh** (`POST /api/feeds/refresh`): 1 request every 30 seconds (burst: 3) per user rather than per IP address, in addition to the API limit

Exceeded requests return `429 Too Many Requests`. `/admin/*` endpoints are not rate limited.

## CORS Policy

CORS is disabled by default, so only same-origin requests are allowed. Setting the `ALLOWED_ORIGIN` environment variable to an exact origin enables cross-origin access for that origin only:
- **Origins**: none by default; exactly one allowlisted origin when `ALLOWED_ORIGIN` is set
- **Methods**: `GET, POST, PUT, DELETE, OPTIONS`
- **Credentials**: cookies included, both same-origin and for the allowlisted cross-origin case
- **Headers**: `Content-Type`, `Authorization`, `X-CSRF-Token`

## API Versioning

The API is unversioned; all endpoints are implicitly v1.

## Other Routes

These routes are not part of the client API:

| Route | Purpose |
|-------|---------|
| `GET /`, `/privacy` | HTML pages, public |
| `GET /account`, `/subscription` | HTML pages, requiring a session |
| `GET /subscription/success`, `/subscription/cancel` | Stripe checkout return pages, registered only when `SUBSCRIPTION_ENABLED=true` |
| `GET` or `POST /cron/*` | Scheduled jobs in `cron.yaml`, restricted to App Engine Cron. See [deployment.md](deployment.md#cronyaml-configuration) |
| `POST /tasks/*` | Cloud Tasks workers, restricted to Cloud Tasks. See [deployment.md](deployment.md#async-task-processing-cloud-tasks) |
| `GET /_ah/warmup` | App Engine warmup request |

## Related Documentation

- [Authentication](authentication.md) - Session cookies, expiry, and OAuth implementation details
- [Security Guidelines](security.md) - CSRF, rate limiting, and input validation
- [Admin Guide](admin.md) - Admin endpoint authentication
- [Troubleshooting Guide](troubleshooting.md) - Common issues