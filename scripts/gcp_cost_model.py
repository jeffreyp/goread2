#!/usr/bin/env python3
"""
GoRead2 Google Cloud cost model.

ONE-OFF PROJECTION, NOT A MAINTAINED TOOL. Written during a single session to
answer "what happens to cost and margin as this app scales from 1 to 100,000
users," before there was any real traffic to measure against. It is not run
in CI, not kept in sync with the code it models, and nobody has committed to
updating it as datastore.go, app.yaml or GCP's own pricing change. Treat its
numbers as illustrative of *relative* magnitude and which code path dominates
cost (see gr-f2gb), not as a budget. Before relying on it again: re-check
every constant below against the current code and current GCP pricing, don't
assume either is still accurate.

Models the two cost drivers that actually scale with users in this app's
architecture (read internal/services/feed_scheduler.go, app.yaml, cron.yaml,
internal/database/datastore.go before trusting these numbers blind):

  1. App Engine Standard (F1 instance, autoscaling 0-10) - internal/app.yaml
  2. Firestore in Datastore mode - internal/database/datastore.go

Feed FETCHING (outbound HTTP to RSS sources + article writes) scales with
*unique feeds*, not user count, because feed_scheduler.go dedupes across
users before fetching. So it is a small, near-flat cost even at 100k users.

The dominant, user-scaling cost is GetUserUnreadCounts (datastore.go ~1756),
called every 5 minutes by every open, visible browser tab (app.js ~2551).
It runs ONE keys-only Article query per subscribed feed, filtered to the
last 90 days (unreadCountWindowDays, datastore.go:49), then one GetMulti
over every matched article's UserArticle record. That means a single poll
can touch hundreds of entities per feed, repeated every 5 minutes, for
every active user, for as long as their tab stays open.

ALL PRICING CONSTANTS BELOW ARE APPROXIMATE (believed correct as of ~2025,
not independently re-verified in this script) and are exactly the kind of
figure that drifts. Before using this for budgeting, check the GCP pricing
calculator / Cloud Billing console for current rates:
  https://cloud.google.com/products/calculator  (plug in your own project)
  https://cloud.google.com/appengine/pricing
  https://cloud.google.com/firestore/pricing

The biggest source of uncertainty isn't the price per operation, it's
KEYS_ONLY_QUERY_DISCOUNT below: whether Firestore-in-Datastore-mode still
bills keys-only/projection queries as cheap "small operations" (the legacy
Cloud Datastore behavior) or as full document reads (current unified
Firestore pricing). This script reports BOTH, because at 100k users the
gap between those two assumptions is roughly the whole Datastore bill.
Resolve it by actually running make test-datastore and checking exported
metrics, or a short load test against a real (non-free-tier) project.

Run: python3 gcp_cost_model.py
"""

from dataclasses import dataclass, field

# --------------------------------------------------------------------------
# Pricing constants (us-central1-ish, approximate, verify before trusting)
# --------------------------------------------------------------------------

APP_ENGINE_F1_HOURLY = 0.05          # $ per F1 instance-hour
APP_ENGINE_FREE_INSTANCE_HOURS_DAY = 28  # free F-class instance-hours/day

FIRESTORE_FREE_READS_DAY = 50_000
FIRESTORE_FREE_WRITES_DAY = 20_000
FIRESTORE_FREE_DELETES_DAY = 20_000

FIRESTORE_READ_PER_100K = 0.036      # $ per 100,000 document reads
FIRESTORE_WRITE_PER_100K = 0.108     # $ per 100,000 document writes
FIRESTORE_DELETE_PER_100K = 0.012    # $ per 100,000 document deletes
FIRESTORE_STORAGE_PER_GIB_MONTH = 0.18
FIRESTORE_FREE_STORAGE_GIB = 1.0

# If True: a keys-only query is billed as 1 cheap "small operation" per
# query (legacy Datastore behavior), not per entity returned.
# If False: billed as 1 full read per entity the query matches (current
# unified Firestore pricing, which is the more likely correct answer today).
KEYS_ONLY_IS_CHEAP = False

EGRESS_PER_GIB = 0.12                 # rough, beyond small daily free tier

# --------------------------------------------------------------------------
# App usage-pattern constants, taken from the code, not guessed
# --------------------------------------------------------------------------

POLL_INTERVAL_MIN = 5          # app.js:2551 - unread-count poll while tab visible
UNREAD_WINDOW_DAYS = 90        # datastore.go:49 - unreadCountWindowDays
CRON_INTERVAL_HOURS = 2        # cron.yaml - "Refresh RSS feeds"
CRON_RUNS_PER_DAY = 24 // CRON_INTERVAL_HOURS

# --------------------------------------------------------------------------
# Assumptions that DO need editing per your real usage - these are guesses
# --------------------------------------------------------------------------

AVG_NEW_ARTICLES_PER_FEED_PER_DAY = 5
ARTICLES_PER_PAGE_LOAD = 50     # pagination page size assumption

# Not every user behaves like a power user (or like whoever's reading this).
# Real RSS-reader populations are lopsided: most registered accounts are
# light/dormant, a middle band checks in regularly, and a small "power user"
# tail subscribes to far more feeds and polls far more often - and that tail
# is also the one most likely to convert to paid, since they get the most
# value out of the product. Modeling the mean alone hides that skew, because
# unread_poll_reads() below is driven by feeds-per-user, which is exactly
# where the skew is biggest.
#
# frac must sum to 1.0 across segments. paid_frac is each segment's own
# free->paid conversion rate (their weighted average should land near
# whatever flat conversion rate you'd otherwise assume - see the sanity
# check printed at startup).
USER_SEGMENTS = [
    # name     frac  feeds  dau_frac  polls/dau  pageloads/dau  markread/dau  paid_frac
    dict(name="light",  frac=0.50, feeds=5,  dau_frac=0.15, polls=1, pageloads=1,  markread=5,  paid_frac=0.02),
    dict(name="medium", frac=0.35, feeds=15, dau_frac=0.35, polls=3, pageloads=4,  markread=20, paid_frac=0.12),
    dict(name="power",  frac=0.15, feeds=50, dau_frac=0.70, polls=8, pageloads=10, markread=60, paid_frac=0.35),
]
assert abs(sum(s["frac"] for s in USER_SEGMENTS) - 1.0) < 1e-9, "segment fractions must sum to 1.0"

# Feed-catalog overlap: as the user base grows, more users subscribe to the
# *same* popular feeds, so unique feed count grows much slower than
# total_subscriptions = users * AVG_FEEDS_PER_USER. This is a judgment call,
# not derived from code - set per tier below.
OVERLAP_UNIQUE_FEEDS = {
    1: 15,
    100: 600,
    1_000: 3_000,
    10_000: 15_000,
    100_000: 60_000,
}

# App Engine throughput assumption: how many requests/sec one F1 instance
# sustains for this handler mix (I/O-bound Go, talking to Firestore).
REQ_PER_SEC_PER_F1_INSTANCE = 5
ACTIVE_HOURS_PER_DAY = 16       # hours/day traffic is actually arriving
PEAK_OVER_AVERAGE = 3.0         # peak-to-average multiplier during active hours

# app.yaml:41 - a real, read-from-the-repo number, not a guess.
MAX_INSTANCES = 10

# app.yaml does NOT set max_concurrent_requests, so GAE's runtime default
# applies. That default is NOT verified here (same category of risk as the
# pricing constants above) - confirm with `gcloud app describe` or current
# App Engine docs before trusting a specific headroom number. It matters
# because REQ_PER_SEC_PER_F1_INSTANCE is really
# (max_concurrent_requests / avg_request_latency_seconds); this script
# sweeps the combined number directly instead of guessing the two factors
# separately.
REQ_PER_SEC_SWEEP = [2, 5, 10, 20, 40]

ARTICLE_ENTITY_KIB = 1.5
USER_ARTICLE_ENTITY_KIB = 0.3

PRICE_PER_USER_MONTHLY = 4.99   # charged to each paying/converted user


@dataclass
class Tier:
    users: int
    reads_day: int = 0
    writes_day: int = 0
    deletes_day: int = 0
    storage_gib: float = 0.0
    instance_hours_day: float = 0.0
    requests_per_day: float = 0.0
    peak_req_per_sec: float = 0.0
    firestore_cost: float = 0.0
    appengine_cost: float = 0.0
    total_cost: float = 0.0
    revenue: float = 0.0
    net: float = 0.0
    paying_users: int = 0
    segment_read_share: dict = field(default_factory=dict)  # name -> fraction of total reads


# Toggle for gr-f2gb: does GetUserUnreadCounts use today's keys-only-scan +
# GetMulti implementation, or the proposed fix?
UNREAD_COUNTS_OPTIMIZED = False

# Firestore aggregation (COUNT) queries are billed per 1,000 index entries
# scanned to produce the count, minimum 1 read - NOT per entity returned.
# https://cloud.google.com/firestore/pricing (verify before trusting; this is
# the other pricing figure in this script most likely to have moved).
AGGREGATION_READS_PER_1000_SCANNED = 1


def unread_poll_reads(feeds_per_user: int) -> int:
    """Reads for one GetUserUnreadCounts call for one user, under whichever
    implementation UNREAD_COUNTS_OPTIMIZED selects.
    """
    matched_per_feed = AVG_NEW_ARTICLES_PER_FEED_PER_DAY * UNREAD_WINDOW_DAYS
    total_matched = feeds_per_user * matched_per_feed
    get_user_feeds_read = feeds_per_user  # cache TTL == poll interval -> frequent misses

    if UNREAD_COUNTS_OPTIMIZED:
        # gr-f2gb's likely-direction fix: replace the keys-only scan + GetMulti
        # with two aggregation COUNT queries per feed (total-in-window count,
        # and this user's read-count in window), the same RunAggregationQuery
        # pattern datastore.go's countFeedArticles already uses elsewhere.
        # This also sidesteps the write-fan-out a naive denormalized counter
        # would introduce (incrementing every subscriber's counter on every
        # new article for a popular feed) - it stays a read-time computation,
        # just a vastly cheaper one. Exact numbers depend on the design this
        # issue still needs; treat this as a best-case target, not a promise.
        reads_per_feed = 2 * max(1, -(-AVG_NEW_ARTICLES_PER_FEED_PER_DAY * UNREAD_WINDOW_DAYS // 1000))
        return feeds_per_user * reads_per_feed + get_user_feeds_read

    # Today's implementation (datastore.go:1756):
    if KEYS_ONLY_IS_CHEAP:
        query_reads = feeds_per_user  # 1 small op per query, not per key
    else:
        query_reads = total_matched   # 1 full read per key returned

    getmulti_reads = total_matched    # UserArticle GetMulti, always full reads

    return query_reads + getmulti_reads + get_user_feeds_read


def model_tier(users: int) -> Tier:
    t = Tier(users=users)
    unique_feeds = OVERLAP_UNIQUE_FEEDS[users]

    reads_from_polling = 0.0
    reads_from_page_loads = 0.0
    writes_from_user_activity = 0.0
    requests_per_day = 0.0
    total_user_articles = 0.0
    total_dau = 0.0
    paying_users = 0.0
    reads_by_segment = {}

    if users == 1:
        # The population-fraction math below approximates a crowd; it isn't
        # meaningful for a single known individual. GoRead2's one real user
        # is an active, paying power user (they built the thing and pay for
        # it), not 0.15 of a statistical power-user sliver, so model them
        # as one power-segment account active every day, not dau_frac of one.
        seg = next(s for s in USER_SEGMENTS if s["name"] == "power")
        dau = 1.0
        total_dau = dau
        paying_users = 1.0
        seg_poll_reads = dau * seg["polls"] * unread_poll_reads(seg["feeds"])
        reads_from_polling = seg_poll_reads
        reads_by_segment[seg["name"]] = seg_poll_reads
        reads_from_page_loads = dau * seg["pageloads"] * ARTICLES_PER_PAGE_LOAD
        writes_from_user_activity = dau * seg["markread"]
        requests_per_day = dau * (seg["polls"] + seg["pageloads"] + seg["markread"])
        total_user_articles = 1 * seg["feeds"] * AVG_NEW_ARTICLES_PER_FEED_PER_DAY * 30
    else:
        for seg in USER_SEGMENTS:
            seg_users = users * seg["frac"]
            dau = seg_users * seg["dau_frac"]
            total_dau += dau
            paying_users += seg_users * seg["paid_frac"]

            seg_poll_reads = dau * seg["polls"] * unread_poll_reads(seg["feeds"])
            reads_from_polling += seg_poll_reads
            reads_by_segment[seg["name"]] = reads_by_segment.get(seg["name"], 0) + seg_poll_reads

            reads_from_page_loads += dau * seg["pageloads"] * ARTICLES_PER_PAGE_LOAD
            writes_from_user_activity += dau * seg["markread"]
            # Each mark-read/star action is its own request, same as a poll
            # or page load (MarkUserArticleRead is called per-article, not
            # batched, in the hot path - BatchSetUserArticleStatus exists
            # but is only used for "mark all read", not routine scrolling).
            requests_per_day += dau * (seg["polls"] + seg["pageloads"] + seg["markread"])
            total_user_articles += seg_users * seg["feeds"] * AVG_NEW_ARTICLES_PER_FEED_PER_DAY * 30

    t.paying_users = int(paying_users)

    # --- Firestore reads/day ---
    cron_feed_list_reads = unique_feeds  # GetAllUniqueFeeds-ish bookkeeping, 1x/cycle
    reads_from_cron = cron_feed_list_reads * CRON_RUNS_PER_DAY

    t.reads_day = int(reads_from_polling + reads_from_page_loads + reads_from_cron)
    total_reads = reads_from_polling + reads_from_page_loads + reads_from_cron or 1
    t.segment_read_share = {name: v / total_reads for name, v in reads_by_segment.items()}

    # --- Firestore writes/day ---
    writes_from_ingestion = unique_feeds * AVG_NEW_ARTICLES_PER_FEED_PER_DAY  # new Article entities
    t.writes_day = int(writes_from_ingestion + writes_from_user_activity)

    # --- Storage ---
    total_articles_stored = unique_feeds * AVG_NEW_ARTICLES_PER_FEED_PER_DAY * UNREAD_WINDOW_DAYS
    storage_kib = (total_articles_stored * ARTICLE_ENTITY_KIB
                   + total_user_articles * USER_ARTICLE_ENTITY_KIB)
    t.storage_gib = storage_kib / (1024 * 1024)

    # --- App Engine instance-hours ---
    requests_per_day += CRON_RUNS_PER_DAY
    t.requests_per_day = requests_per_day
    avg_req_per_sec_active = requests_per_day / (ACTIVE_HOURS_PER_DAY * 3600)
    t.peak_req_per_sec = avg_req_per_sec_active * PEAK_OVER_AVERAGE
    instances_needed = max(1 if total_dau > 0 else 0, t.peak_req_per_sec / REQ_PER_SEC_PER_F1_INSTANCE)
    t.instance_hours_day = instances_needed * ACTIVE_HOURS_PER_DAY

    # --- Monthly cost ---
    reads_month = t.reads_day * 30
    writes_month = t.writes_day * 30
    free_reads_month = FIRESTORE_FREE_READS_DAY * 30
    free_writes_month = FIRESTORE_FREE_WRITES_DAY * 30

    billable_reads = max(0, reads_month - free_reads_month)
    billable_writes = max(0, writes_month - free_writes_month)

    firestore_ops_cost = (billable_reads / 100_000 * FIRESTORE_READ_PER_100K
                          + billable_writes / 100_000 * FIRESTORE_WRITE_PER_100K)
    billable_storage = max(0.0, t.storage_gib - FIRESTORE_FREE_STORAGE_GIB)
    firestore_storage_cost = billable_storage * FIRESTORE_STORAGE_PER_GIB_MONTH
    t.firestore_cost = firestore_ops_cost + firestore_storage_cost

    instance_hours_month = t.instance_hours_day * 30
    free_instance_hours_month = APP_ENGINE_FREE_INSTANCE_HOURS_DAY * 30
    billable_instance_hours = max(0, instance_hours_month - free_instance_hours_month)
    t.appengine_cost = billable_instance_hours * APP_ENGINE_F1_HOURLY

    t.total_cost = t.firestore_cost + t.appengine_cost
    t.revenue = t.paying_users * PRICE_PER_USER_MONTHLY
    t.net = t.revenue - t.total_cost
    return t


def fmt_money(v: float) -> str:
    return f"${v:,.2f}"


def main():
    global KEYS_ONLY_IS_CHEAP
    tiers = [1, 100, 1_000, 10_000, 100_000]

    weighted_conversion = sum(s["frac"] * s["paid_frac"] for s in USER_SEGMENTS)
    print("User segments (frac of users, feeds, DAU-frac, polls/dau, pageloads/dau, "
          "markread/dau, paid_frac):")
    for s in USER_SEGMENTS:
        print(f"  {s['name']:>6}: frac={s['frac']:.0%} feeds={s['feeds']:>3} "
              f"dau_frac={s['dau_frac']:.0%} polls={s['polls']:>2} "
              f"pageloads={s['pageloads']:>2} markread={s['markread']:>3} "
              f"paid_frac={s['paid_frac']:.0%}")
    print(f"  -> blended conversion rate: {weighted_conversion:.1%} "
          f"(compare to the flat 10% assumed previously)")
    print(f"\nKEYS_ONLY_IS_CHEAP = {KEYS_ONLY_IS_CHEAP}  "
          f"(flip this to see the other pricing scenario)\n")

    header = f"{'Users':>8} {'Paying':>8} {'Reads/day':>14} {'Writes/day':>12} {'InstHrs/day':>12} " \
              f"{'Storage GiB':>12} {'Firestore $/mo':>15} {'AppEngine $/mo':>15} {'Total $/mo':>12} " \
              f"{'Revenue $/mo':>13} {'Net $/mo':>13}"
    print(header)
    print("-" * len(header))
    for u in tiers:
        t = model_tier(u)
        print(f"{t.users:>8,} {t.paying_users:>8,} {t.reads_day:>14,} {t.writes_day:>12,} "
              f"{t.instance_hours_day:>12.1f} {t.storage_gib:>12.2f} "
              f"{fmt_money(t.firestore_cost):>15} {fmt_money(t.appengine_cost):>15} "
              f"{fmt_money(t.total_cost):>12} {fmt_money(t.revenue):>13} {fmt_money(t.net):>13}")

    print()
    print("Re-running with KEYS_ONLY_IS_CHEAP = True (legacy keys-only discount):")
    KEYS_ONLY_IS_CHEAP = True
    print(header)
    print("-" * len(header))
    for u in tiers:
        t = model_tier(u)
        print(f"{t.users:>8,} {t.paying_users:>8,} {t.reads_day:>14,} {t.writes_day:>12,} "
              f"{t.instance_hours_day:>12.1f} {t.storage_gib:>12.2f} "
              f"{fmt_money(t.firestore_cost):>15} {fmt_money(t.appengine_cost):>15} "
              f"{fmt_money(t.total_cost):>12} {fmt_money(t.revenue):>13} {fmt_money(t.net):>13}")

    KEYS_ONLY_IS_CHEAP = False
    print("\nShare of total unread-polling reads contributed by each segment (any tier - "
          "the ratio is scale-invariant since every tier uses the same segment mix):")
    t = model_tier(10_000)
    for name, share in sorted(t.segment_read_share.items(), key=lambda kv: -kv[1]):
        seg = next(s for s in USER_SEGMENTS if s["name"] == name)
        print(f"  {name:>6} ({seg['frac']:.0%} of users): {share:.1%} of polling reads")

    print_before_after(tiers)
    print_capacity_analysis(tiers)


def print_capacity_analysis(tiers):
    """app.yaml:41 caps max_instances at 10. Check, across a sweep of
    plausible per-instance throughput assumptions (since actual throughput
    for this handler mix on F1 is unmeasured - no load test, no production
    traffic yet), at what user count that ceiling first gets hit, and with
    the unoptimized (gr-f2gb BEFORE) read pattern, since more Datastore
    round-trips per request means *lower* real throughput than a simple
    JSON-only endpoint would get, not higher.
    """
    global REQ_PER_SEC_PER_F1_INSTANCE, UNREAD_COUNTS_OPTIMIZED
    UNREAD_COUNTS_OPTIMIZED = False

    print("\n" + "=" * 90)
    print("App Engine max_instances: 10 cap (app.yaml:41) - real headroom check")
    print("=" * 90)
    print("UNVERIFIED: max_concurrent_requests is not set in app.yaml, so the req/sec-per-")
    print("instance figure below is swept rather than assumed. Confirm the real number with")
    print("gcloud app describe + an actual load test before trusting a specific tier.\n")

    header = f"{'Users':>8} {'Peak req/s':>11}"
    for cap in REQ_PER_SEC_SWEEP:
        header += f" {'@'+str(cap)+'/s':>10}"
    print(header)
    print("-" * len(header))

    first_breach = {cap: None for cap in REQ_PER_SEC_SWEEP}
    for u in tiers:
        t = model_tier(u)
        row = f"{t.users:>8,} {t.peak_req_per_sec:>11.2f}"
        for cap in REQ_PER_SEC_SWEEP:
            needed = max(1, t.peak_req_per_sec / cap) if t.peak_req_per_sec > 0 else 0
            flag = "OK" if needed <= MAX_INSTANCES else f"{needed:.0f}✗"
            row += f" {flag:>10}"
            if needed > MAX_INSTANCES and first_breach[cap] is None:
                first_breach[cap] = u
        print(row)

    print(f"\n(✗ = instances needed exceeds the max_instances:{MAX_INSTANCES} cap at that "
          f"req/s-per-instance assumption; number shown is instances that would be needed.)")
    print("\nFirst tier where the cap is breached, by throughput assumption:")
    for cap in REQ_PER_SEC_SWEEP:
        tier = first_breach[cap]
        print(f"  {cap:>3} req/s/instance: {'never in 1-100k range' if tier is None else f'{tier:,} users'}")

    UNREAD_COUNTS_OPTIMIZED = False


def print_before_after(tiers):
    """gr-f2gb before/after: today's GetUserUnreadCounts vs the proposed
    aggregation-COUNT-query fix. Held at KEYS_ONLY_IS_CHEAP = False (today's
    likely-correct billing) for both sides, so the delta is purely the code
    change, not a pricing-assumption swing.
    """
    global UNREAD_COUNTS_OPTIMIZED, KEYS_ONLY_IS_CHEAP
    KEYS_ONLY_IS_CHEAP = False

    print("\n" + "=" * 90)
    print("gr-f2gb BEFORE/AFTER: GetUserUnreadCounts optimization impact on margin")
    print("=" * 90)

    header = f"{'Users':>8} {'Firestore $/mo':>15} {'Total $/mo':>12} {'Revenue $/mo':>13} " \
              f"{'Net $/mo':>12} {'Margin %':>9}"

    results = {}
    for optimized in (False, True):
        UNREAD_COUNTS_OPTIMIZED = optimized
        rows = [model_tier(u) for u in tiers]
        results[optimized] = rows

    for label, optimized in (("BEFORE (current code)", False), ("AFTER (gr-f2gb fix)", True)):
        print(f"\n{label}:")
        print(header)
        print("-" * len(header))
        for t in results[optimized]:
            margin = (t.net / t.revenue * 100) if t.revenue else 0.0
            print(f"{t.users:>8,} {fmt_money(t.firestore_cost):>15} {fmt_money(t.total_cost):>12} "
                  f"{fmt_money(t.revenue):>13} {fmt_money(t.net):>12} {margin:>8.1f}%")

    print("\nDelta at each tier (before -> after):")
    print(f"{'Users':>8} {'Firestore $/mo':>26} {'Margin %':>22}")
    for b, a in zip(results[False], results[True]):
        b_margin = (b.net / b.revenue * 100) if b.revenue else 0.0
        a_margin = (a.net / a.revenue * 100) if a.revenue else 0.0
        print(f"{b.users:>8,} {fmt_money(b.firestore_cost):>12} -> {fmt_money(a.firestore_cost):>10} "
              f"{b_margin:>9.1f}% -> {a_margin:>8.1f}%")

    UNREAD_COUNTS_OPTIMIZED = False


if __name__ == "__main__":
    main()
