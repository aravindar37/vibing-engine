# catalog: the app definitions and their data generators

The 600 app definitions in [`../app-definitions.json`](../app-definitions.json) are generated here, from 120 blueprints (60 per batch). A **blueprint** describes one kind of app (a task manager, a store, a booking site and so on): its collections, field generators, indexes and API endpoints. The builder expands every blueprint into five apps (variants) of different size and complexity, checks them, and writes the three definition files: `.json` (read by the engine), `.md` (the reference) and `.html` (a page for people).

Needs Python 3 and `pip install -r requirements.txt` (pymongo and mongomock). Run everything from the repository root.

| File | What it does |
|---|---|
| `bp_*.py`, `bp2_*.py` | The blueprints: `bp_*` for batch 1 (productivity, business, e-commerce, social, finance, health, education, lifestyle, media, developer tools) and `bp2_*` for batch 2 (travel and logistics, hospitality and HR, health and community, IoT, sports and media, finance, education and AI, marketing and home). |
| `dsl.py` | The small language the blueprints are written in: `C(...)` for a collection, and `get`, `lst`, `cnt`, `agg`, `ins`, `upd`, `dele`, `txn`, `blk` and so on for an API. |
| `build_app_definitions.py` | Expands the blueprints into 600 apps, assigns size tier, complexity and index profile, lints everything and writes `app-definitions.json`, `.md` and `.html`. It fails when a rule is broken (counts, index split, route conflicts, literal values in queries). |
| `app_definitions_template.html` | The page template for `app-definitions.html`. |
| `validate_definitions.py` | Static checks of the blueprints, and with `--functional` a run of every API through the reference implementation on `mongomock`. |
| `refimpl.py` | The **reference implementation of the data generators** in Python: deterministic field generators, parameter generators and the execution of every API operation. It is the executable specification of what the Go engine must do. |
| `crosscheck_go.py` | Compares documents written by the Go seeder (`seeder dump`) with the ones the reference implementation generates. |
| `gocheck/` | A small Go program that reads `app-definitions.md` and checks that every field generator, parameter and route in it can be compiled and registered. |

## Commands

```bash
pip install -r catalog/requirements.txt

python3 catalog/build_app_definitions.py          # rewrites app-definitions.json, .md and .html
python3 catalog/validate_definitions.py           # static checks; add --functional for the run on mongomock
(cd catalog/gocheck && go run .)                  # the Go side can compile every definition in app-definitions.md

(cd engine && go build -o seeder ./cmd/seeder)
python3 catalog/crosscheck_go.py engine/seeder    # the Go seeder and the Python reference produce identical documents
```

The output is deterministic: running the builder again without changes leaves the three files byte for byte the same.

The validator prints findings by severity. At the time of writing it reports no errors: 2 notes (a self-referencing collection, an API that drains its own state) and, with `--functional` (about 40 seconds), 8 `low-hit` warnings for filters that returned nothing in most runs against the small mock data set. They mean that a filter may return few or no documents; they have not been investigated against the full-size data.

## How a blueprint looks

```python
from dsl import *

bp('task-manager', 'Productivity', 'Task / to-do manager',
   'Task lists with status, priority, due dates, projects and comments.',
   [C('users', 'x0.1', 1, 'name:name,email:email,role:enum(owner:10,member:90),created_at:date(700)', ['email']),
    C('tasks', 'main', 1, 'user_id:ref(users),title:title,status:enum(todo:50,doing:30,done:20),due:around(45)', ['user_id,status,-created_at'])],
   [get('get_task', 1, '/tasks/{id}', 'tasks'),
    lst('list_user_tasks', 1, '/users/{user_id}/tasks', 'tasks', {'user_id': '@user_id', 'status': '@status?'}, {'created_at': -1}),
    ins('create_task', 1, '/tasks', 'tasks'),
    upd('update_task_status', 1, '/tasks/{id}', 'tasks', {'_id': '@id'}, {'$set': {'status': '@status'}})],
   ('tasks', 'priority', ['low,medium,high', 'p3,p2,p1', 'minor,normal,major,critical', 'later,soon,today', 'chore,errand,work,study']),
   [('Student To-Do', 'Assignments and deadlines for one student'), ('Team Task Tracker', '...'),
    ('Household Chores', '...'), ('Freelancer Task Log', '...'), ('Sprint Backlog', '...')])
```

- A **collection** is `C(name, size, level, fields, indexes)`. `size` is relative to the app's main collection (`main`, `x5`, `x0.1`). `fields` is a list of `name:generator`, for example `enum(todo:50,doing:30,done:20)`, `date(365)`, `ref(users)` or `text`. The indexes (`'user_id,status,-created_at'`) are created only in the apps whose profile is `indexed`.
- An **API** is a route plus one MongoDB operation. `@name` in a query is a parameter filled by the load generator from real values of the data (`'@status?'`: the clause is included in about half of the requests).
- **Levels** decide which variants get which collections and APIs: 1 for every app, 2 and 3 for extra simple variants, 4 for medium apps only. The five variants of a blueprint therefore differ in size, collections and API count.
- Each blueprint ends with a vocabulary (five value lists, one per variant) and five app names with taglines.

## The index split

Whether an app is `indexed` or `unindexed` is decided in `build_app_definitions.py`: `indexed_variants()` (batch 1), `INDEXED_EXTRA` (twelve more apps of batch 1) and `indexed_variants2()` (batch 2). Together 312 of the 600 apps are indexed, and the build fails if fewer than 60% of all queries (find, findOne, count, distinct, aggregate) are served by an index. After a change of the split, load the new indexes into a database that already holds the data with `seeder seed --apps <ids> --indexes-only` (see [`engine/README.md`](../engine/README.md)).
