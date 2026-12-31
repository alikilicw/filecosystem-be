# filecosystem-be

The Filecosystem API: a Go monolith that accepts uploads, queues transformation
jobs and hands back results. Heavy lifting happens in
[`filecosystem-workers`](../filecosystem-workers); the two talk over RabbitMQ.

```
browser ──────────bytes─────────────> S3
   │                                   ^
   │ metadata                          │ fetch
   v                                   │
  api ──job.image─────> rabbitmq ──> worker
   ^                                   │
   └──────────── job.result ───────────┘
```

File bytes never pass through the API. It signs an upload form, the browser POSTs
straight to S3, and the client reports back that it did. Nothing inspects what
actually landed there, so a file's recorded type and size stay the client's
word.

The API owns MongoDB and object storage metadata. Workers never touch the
database; they report outcomes as events and the API applies them.

## Requirements

- Go 1.25+
- Docker (MongoDB and RabbitMQ run in containers)
- An Amazon S3 bucket and credentials

## Getting started

```bash
cp .env.example .env   # fill in S3_BUCKET, S3_ACCESS_KEY, S3_SECRET_KEY, S3_REGION
make infra-up          # mongodb + rabbitmq
make run               # API on http://localhost:8080
```

In another terminal, start a worker from the `filecosystem-workers` repository
(same S3 settings in its `.env`).

To run everything in containers instead:

```bash
make apps-up           # builds and starts the API and a worker too
make logs
```

| Service          | URL                                            |
| ---------------- | ---------------------------------------------- |
| API              | http://localhost:8080                          |
| RabbitMQ console | http://localhost:15672 (filecosystem / filecosystem) |
| MongoDB          | localhost:27017 (filecosystem / filecosystem, authSource=admin) |

Object storage is Amazon S3. Leave `S3_ENDPOINT` empty so the SDK uses the
regional AWS endpoint. The bucket must already exist; the API only checks it
on startup.

Because browsers upload to the bucket directly, the bucket has to allow it:

```bash
make s3-cors           # edit deploy/s3-cors.json first if your origin differs
```

Without that, uploads fail in the browser with an opaque network error while
`curl` still works, since `curl` sends no preflight.

## Uploads

An upload is a three-step handshake. The API never receives file bytes.

1. `POST /api/v1/files` with the file's name, type and size. The response holds
   the reserved file (`status: pending`), an `upload_url`, the `upload_fields`
   of a presigned S3 POST policy, and its `upload_expires_at`.
2. `POST` a `multipart/form-data` form to `upload_url`: every entry of
   `upload_fields` first, then the file as the last field, named `file`. The
   signed policy pins the key, the content type and the exact size in bytes,
   and S3 itself rejects an upload that differs (`EntityTooLarge`,
   `EntityTooSmall`, `AccessDenied`). What the bytes actually are is still not
   checked.
3. `POST /api/v1/files/{id}/complete`. This is the only signal the API gets that
   an object appeared, and it is what makes the file usable. The response comes
   back `ready`. Calling it more than once is safe.

| Status    | Meaning                                          |
| --------- | ------------------------------------------------ |
| `pending` | URL issued, waiting for the client to upload      |
| `ready`   | Client reported the upload; usable as a job source |

Only a `ready` file may be used as a job source. The declared size and type are
enforced by S3, but the content is not inspected, so a mislabelled upload is
only caught when a worker fails to decode it and the job comes back `failed`.

Upload URLs nobody used, and uploads nobody reported, are swept together with
their objects after twice `UPLOAD_TTL`: S3 checks the ticket when an upload
starts, so one that began in time may still be running when it lapses.

## Deletion

A file is deleted `FILE_IDLE_TTL` (1h) after the last edit of its session, and
`FILE_MAX_AGE` (24h) after upload at the latest. Creating a session, editing,
undo and reset restart the hour; reading and downloading do not. Every file a
session uses, including those an edit added, is kept and deleted with it.

- An expired file is gone from the API at once: every route answers 404.
- A sweep runs at startup and every minute, and deletes all that has expired:
  the jobs and sessions, then every object under `sessions/<id>/`, then the
  upload, and the file's record last. If anything fails the record stays, and
  the next sweep tries again.
- A worker that finishes after its file was deleted has its output discarded.
- Objects are stored with `Cache-Control: private`, so CloudFront keeps no copies
  beyond its cache policy's minimum TTL. Keep that minimum at 0 or 1 second.

The bucket needs `s3:ListBucket`, `s3:PutObject`, `s3:GetObject` and
`s3:DeleteObject`.

## Usage log

Deleting a file leaves nothing to count, so each session also has a record in
`usage_sessions` that outlives it, for `USAGE_TTL` (90 days). It is created when
a session opens, and gets one event per job that succeeds, fails or cannot be
queued:

```js
{
  _id: "<random, not the session id>",
  user_id: null,               // for when there are accounts
  visitor_id: "<random>",      // X-Visitor-Id, when the browser sends one
  kind: "document",
  started_at, expires_at,
  events: [{ group: "organize", tool: "extract-pages", operations: ["remove_pages"], status: "succeeded", at }]
}
```

- It must never hold a file name, an id of a file or session, an IP address, or
  what a user typed.
- `tool` is the page the client says it is on, checked against `usageTools` in
  `internal/service/usage_tools.go`. A new tool page has to be added there, or
  it is logged as `unknown`.
- `operations` is worked out from the request. `source` is a file being opened,
  which for tools like Word to PDF is the whole job.
- A log that cannot be written never fails a job. A job whose file is deleted
  while it runs, or whose worker is lost, is not logged.

Jobs and failures per tool, not counting files merely opened:

```js
db.usage_sessions.aggregate([
  { $unwind: "$events" },
  { $match: { $or: [
    { "events.operations": { $ne: "source" } },
    { "events.tool": { $in: ["repair", "unlock", "scan", "word-to-pdf", "excel-to-pdf", "powerpoint-to-pdf", "html-to-pdf"] } },
  ] } },
  { $group: {
    _id: { kind: "$kind", tool: "$events.tool" },
    jobs: { $sum: 1 },
    failed: { $sum: { $cond: [{ $eq: ["$events.status", "failed"] }, 1, 0] } },
  } },
  { $sort: { jobs: -1 } },
])
```

Merge and JPG to PDF can finish without an edit, when the pages are taken in the
order they were opened, so this undercounts them; count their `source` events to
see how often they were opened.

## HTTP API

| Method | Path                             | Purpose                                          |
| ------ | -------------------------------- | ------------------------------------------------ |
| GET    | `/healthz`                       | Liveness                                          |
| GET    | `/readyz`                        | Readiness, including MongoDB and broker           |
| POST   | `/api/v1/files`                  | Reserve a file and get a presigned upload URL     |
| POST   | `/api/v1/files/{id}/complete`    | Report the upload finished, making the file ready |
| DELETE | `/api/v1/files/{id}`             | Delete an upload no session uses yet              |
| DELETE | `/api/v1/{family}/sessions/{id}` | Delete a session, its uploads and its results     |
| POST   | `/api/v1/image/jobs`             | Queue a pipeline job on an uploaded image         |
| GET    | `/api/v1/jobs/{id}`              | Job status plus signed result URLs                |
| GET    | `/api/v1/jobs/{id}/download`     | Redirect to the signed result URL                 |

Uploading a file and exporting an edit of it:

```bash
# 1. reserve it and get an upload form
curl -s http://localhost:8080/api/v1/files \
  -H 'Content-Type: application/json' \
  -d '{"filename":"photo.jpg","content_type":"image/jpeg","size_bytes":184320}'

# 2. send the bytes straight to S3: one --form-string per entry of
#    upload_fields, then the file last
curl -s '<upload_url>' \
  --form-string 'key=<upload_fields.key>' \
  --form-string '<field>=<value>' \
  -F 'file=@photo.jpg'

# 3. report the upload; the file comes back ready
curl -s -X POST http://localhost:8080/api/v1/files/<id>/complete

# 4. queue the edit: halve it, then save as WebP
curl -s http://localhost:8080/api/v1/image/jobs \
  -H 'Content-Type: application/json' \
  -d '{"file_id":"<id>","operation":"pipeline","params":{"format":"webp","quality":80,"steps":[{"op":"resize","width":960,"height":540}]}}'
```

`pipeline` is the only operation. Its parameters:

| Parameter        | Meaning                                                          |
| ---------------- | ---------------------------------------------------------------- |
| `steps`          | The edits, in order: `resize`, `crop`, `rotate`, `flip`, `pixelate`, `grayscale` (at most 50) |
| `format`         | `jpeg`, `png` or `webp`; defaults to the source format, or PNG for GIF and BMP |
| `quality`        | 1–100, default 82                                                 |
| `target_bytes`   | Pick the highest quality whose output fits under this            |
| `strip_metadata` | Drop EXIF and other metadata                                     |

Each step's fields are documented on `ImageStep` in
`internal/contracts/contracts.go`. Accepted uploads are JPEG, PNG, WebP, GIF
and BMP.

## Layout

```
cmd/api            entrypoint and wiring
internal/config    environment configuration
internal/contracts queue message schema, mirrored in filecosystem-workers
internal/db        MongoDB client and indexes
internal/domain    core types and error sentinels
internal/httpapi   router, middleware and handlers
internal/queue     RabbitMQ client with reconnect
internal/repository MongoDB access
internal/service   upload URLs, image jobs and inbound worker events
internal/storage   Amazon S3 object storage
deploy             bucket CORS policy for browser uploads
```

`internal/contracts/contracts.go` is duplicated byte-for-byte in the workers
repository. Change both together or the queue protocol breaks. It also holds the
accepted-upload table the API screens declared types against.

Collections: `files`, `jobs`, `sessions` and `usage_sessions`. Indexes are created on boot (`expires_at`,
`status` + `updated_at`, `file_id`, `status`).

## Adding a new file family

1. Add the kind and its operations to `internal/contracts`, and its accepted
   input types to the `inputMimes` table there.
2. Add a service under `internal/service`.
3. Mount a namespace such as `/api/v1/video` in `internal/httpapi/server.go`.
4. Declare the queue and binding in `internal/queue/queue.go`.
5. Add the family to `FAMILIES` in the frontend's `src/lib/tools.ts`, which is
   the only place the supported families are listed.
