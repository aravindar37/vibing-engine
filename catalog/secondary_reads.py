#!/usr/bin/env python3
"""Classify the blueprints and endpoints of app-definitions.json by whether their reads tolerate stale data, so that
they can be sent to a secondary member of a replica set (the proxy's "honor read preference" mode).

Writes secondary-reads.json (read by the engine) and secondary-reads.md (the reasons, for people).

Two kinds of use, as real apps do them:
  app  - the connection string carries readPreference=secondaryPreferred: EVERY read of the app may be served by a
         secondary, so every read must tolerate stale data. Read-mostly content, reference data, dashboards over data
         that is ingested by others, leaderboards and time series.
  ops  - the connection string stays on the primary; single read operations choose a secondary. Reports, statistics,
         browse and search endpoints of apps that otherwise need read-your-writes.

Rules (a read tolerates stale data when a second or two of replication lag changes nothing the user does next):
  * a read that follows the user's own write and shows it ("my tasks", "my cart", "my bookings", a record that was just
    created) needs the primary;
  * a decision that depends on the value (stock to sell, a slot to book, a balance, a quota, a flag, a login) needs
    the primary;
  * a count, a total, a distribution, a trend, a ranking, a catalogue or search result over data that many users
    change tolerates stale data.
"""
import json, os, sys

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(HERE)
d = json.load(open(os.path.join(ROOT, 'app-definitions.json')))

# ---- whole apps: every read tolerates stale data
APP = {
    'blog-cms': 'published posts are read by many visitors; an editor can wait a second to see an edit',
    'product-catalog': 'catalogue, search and review reads; prices and descriptions change rarely',
    'news-aggregator': 'article feeds, tags and trends over ingested articles',
    'podcast-episodes': 'public show and episode pages, download statistics',
    'video-library': 'public videos, channels, trends, watch statistics',
    'recipe-book': 'public recipes and search',
    'real-estate': 'listing search and statistics',
    'game-leaderboard': 'leaderboards and score statistics are ranked views over many writers',
    'event-analytics': 'dashboard over ingested events',
    'iot-dashboard': 'dashboard over sensor readings written by devices',
    'webhook-logger': 'log reads over ingested requests',
    'uptime-monitor': 'status page over ingested checks',
    'feedback-nps': 'dashboards over submitted feedback',
    'smart-home': 'readings and device state shown on a dashboard (seconds of lag are normal for sensors)',
    'energy-metering': 'meter readings, usage and bills are batch data',
    'fleet-gps': 'positions shown on a map refresh every few seconds',
    'sports-league': 'fixtures, tables and top scorers',
    'ci-build-history': 'build history and pass-rate statistics',
    'campaign-analytics': 'dashboards over campaign events',
    'transit-timetable': 'timetables, routes and alerts',
    'knowledge-base': 'wiki pages are read by many more people than edit them',
    'portfolio-linkinbio': 'public profile pages and click statistics',
}

# ---- apps that need the primary for most reads, but have endpoints that tolerate stale data
# Every aggregate/distinct endpoint (reports, statistics) is added automatically except in NEVER; this adds named
# browse/search endpoints over reference or public data.
EXTRA_OPS = {
    'social-feed': ['global_timeline', 'find_people'],
    'forum-qa': ['search_titles', 'topic_questions'],
    'marketplace': ['browse_category', 'search_titles'],
    'reviews-ratings': ['top_in_category', 'most_helpful'],
    'music-playlists': ['top_by_genre', 'by_artist', 'search_titles'],
    'watchlist-reviews': ['browse', 'by_year', 'search_names'],
    'course-lms': ['courses_by_topic', 'search_courses'],
    'quiz-flashcards': ['public_decks'],
    'nutrition-planner': ['search_foods', 'foods_by_category'],
    'mood-journal': ['prompts_by_category'],
    'restaurant-reservations': ['find_restaurants', 'menu_section'],
    'recruiting-ats': ['open_jobs'],
    'ebook-library': ['genre_top', 'by_author', 'cheap_books'],
    'library-lending': ['genre_shelf', 'by_author'],
    'prompt-library': ['browse_public', 'by_tag'],
    'volunteer-shifts': ['by_cause', 'with_skill'],
    'neighborhood-board': ['category_feed', 'pinned'],
    'hr-directory': ['search_name'],
    'crm': ['search_company'],
    'photo-gallery': ['photos_by_tag'],
    'bookmark-manager': ['search_titles'],
    'notes-docs': [],
    'asset-metadata': ['assets_by_tag'],
    'supplier-portal': ['tier_suppliers'],
}

# ---- apps where a read is a decision or follows the user's own write: no endpoint is moved
NEVER = {
    'chat-messaging': 'a message must show at once; unread counts drive the UI',
    'cart-checkout': 'the cart and the order follow the shopper\'s own writes',
    'appointment-booking': 'free slots decide a booking',
    'hotel-booking': 'availability decides a booking',
    'parking-reservations': 'free bays decide a reservation',
    'ride-booking': 'a ride is matched and tracked as it changes',
    'event-ticketing': 'tickets sold decide whether a ticket can be sold',
    'api-keys-quota': 'quota and key checks are decisions',
    'feature-flags': 'a flag change must apply at once',
    'admin-dashboard': 'user, role and session reads are access decisions',
    'subscription-billing': 'billing state is money',
    'loan-tracker': 'loan state is money',
    'pos-orders': 'open tickets and payments are live',
    'bill-splitting': 'balances are money',
    'warehouse-picking': 'open lines are work being assigned',
    'delivery-routes': 'routes and proof of delivery are live',
    'medication-reminders': 'doses and refills are health decisions',
    'pharmacy-inventory': 'stock and expiry are safety decisions',
    'lab-samples': 'sample state is traceability',
    'inventory': 'stock decides what can be sold',
    'url-shortener': 'a new link must resolve at once',
    'polls-voting': 'results follow the voter\'s own vote',
    'car-rental': 'availability decides a booking',
    'shift-scheduling': 'rosters and swaps are being edited',
    'school-attendance': 'attendance is entered and read the same day',
    'insurance-claims': 'claim state is a decision',
    'permit-applications': 'application state is a decision',
    'case-management': 'case state is a decision',
    'vaccination-tracker': 'dose records are health decisions',
    'invoicing': 'invoice and payment state is money',
    'purchase-orders': 'approval state is a decision',
    'coupons-loyalty': 'coupon redemption is a decision',
    'order-tracking': 'status follows each event',
    'food-delivery': 'order state is live',
    'catering-orders': 'order state is live',
    'budget-planner': 'user\'s own budget follows their writes',
    'expense-tracker': 'user\'s own totals follow their writes',
    'task-manager': 'user\'s own tasks follow their writes',
    'kanban-board': 'user\'s own cards follow their writes',
    'habit-tracker': 'user\'s own check-ins follow their writes',
}

R = {'find', 'findOne', 'countDocuments', 'distinct', 'aggregate'}
blueprints = {b['id']: b for b in d['blueprints']}
bad = [x for x in list(APP) + list(EXTRA_OPS) + list(NEVER) if x not in blueprints]
if bad:
    sys.exit('unknown blueprints: %s' % bad)
both = set(APP) & set(NEVER) | set(APP) & set(EXTRA_OPS) | set(NEVER) & set(EXTRA_OPS)
if both:
    sys.exit('blueprints in two lists: %s' % both)

ops, ops_reason = {}, {}
for bid, b in blueprints.items():
    if bid in APP or bid in NEVER:
        continue
    ids = {a['id']: a for a in b['apis']}
    pick = [a['id'] for a in b['apis'] if a['op'] in ('aggregate', 'distinct')]
    for x in EXTRA_OPS.get(bid, []):
        if x not in ids:
            sys.exit('%s: unknown api %s' % (bid, x))
        if ids[x]['op'] not in R:
            sys.exit('%s.%s is not a read' % (bid, x))
        if x not in pick:
            pick.append(x)
    if pick:
        ops[bid] = pick

out = {
    'mode': 'secondaryPreferred',
    'notes': 'app: blueprints whose reads all tolerate stale data (connection-string read preference). ops: endpoints of '
             'the other blueprints that tolerate stale data (read preference per operation). Generated by '
             'catalog/secondary_reads.py; the reasons are in secondary-reads.md.',
    'app': APP,
    'ops': ops,
}
json.dump(out, open(os.path.join(ROOT, 'secondary-reads.json'), 'w'), indent=1)
open(os.path.join(ROOT, 'secondary-reads.json'), 'a').write('\n')

per = {}
for a in d['apps']:
    per[a['bp']] = per.get(a['bp'], 0) + 1
n_app = sum(per[b] for b in APP)
n_ops = sum(per[b] for b in ops)
n_never = sum(per[b] for b in NEVER)
n_rest = len(d['apps']) - n_app - n_ops - n_never

md = ['# Which apps can read from secondaries', '',
      'Generated by `catalog/secondary_reads.py` from `app-definitions.json`; the engine reads `secondary-reads.json`.', '',
      'A read tolerates stale data when a second or two of replication lag changes nothing the user does next. Reads that follow '
      "the user's own write and show it, and reads that decide something (stock, a free slot, a balance, a quota, a flag), need the primary.", '',
      '| Class | Blueprints | Apps of %d | How it is used |' % len(d['apps']),
      '|---|---|---|---|',
      '| **app** | %d | %d | `readPreference=secondaryPreferred` in the connection string: every read of the app |' % (len(APP), n_app),
      '| **ops** | %d | %d | primary by default; the listed endpoints use a collection handle with `secondaryPreferred` |' % (len(ops), n_ops),
      '| never | %d | %d | no endpoint moved (read-your-writes or a decision depends on the read) |' % (len(NEVER), n_never),
      '| none | %d | %d | no endpoint qualifies |' % (len(blueprints) - len(APP) - len(ops) - len(NEVER), n_rest), '',
      '## Whole apps (connection string)', '', '| Blueprint | Group | Apps | Why |', '|---|---|---|---|']
for bid, why in APP.items():
    md.append('| %s | %s | %d | %s |' % (bid, blueprints[bid]['group'], per[bid], why))
md += ['', '## Single endpoints (per operation)', '', '| Blueprint | Apps | Endpoints on a secondary | Endpoints that stay on the primary |', '|---|---|---|---|']
for bid, pick in ops.items():
    rest = [a['id'] for a in blueprints[bid]['apis'] if a['id'] not in pick]
    md.append('| %s | %d | %s | %s |' % (bid, per[bid], ', '.join(pick), ', '.join(rest)))
md += ['', '## Not moved', '', '| Blueprint | Apps | Why |', '|---|---|---|']
for bid, why in NEVER.items():
    md.append('| %s | %d | %s |' % (bid, per[bid], why))
open(os.path.join(ROOT, 'secondary-reads.md'), 'w').write('\n'.join(md) + '\n')
print('app-level blueprints %d (%d apps), op-level blueprints %d (%d apps), never %d (%d apps)' % (len(APP), n_app, len(ops), n_ops, len(NEVER), n_never))
