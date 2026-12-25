# 05 — Daemon API & Integration Contract

The Go core daemon exposes an HTTP/JSON API over a **per-user Unix Domain Socket** by default:

- **Default socket**: `$XDG_RUNTIME_DIR/dentry.sock` (fallback: `/tmp/dentry-<uid>.sock`), created with mode **`0600`**.
- **Opt-in dev TCP**: `--tcp 127.0.0.1:8080` (disabled by default; no wildcard CORS header).
- **Body limit**: `1 MiB` (`http.MaxBytesReader`) with `DisallowUnknownFields()`.

Both the **Fyne v2 desktop UI (`desktop/`)** and local debugging tools (`curl --unix-socket`) communicate exclusively through this daemon.

---

## 1. Endpoints Overview

| Method | Path | Description |
| :--- | :--- | :--- |
| `GET` | `/api/v1/health` | Service health & transport info |
| `GET` | `/api/v1/stats` | Storage totals, hardlink-aware duplicate waste, stale totals, category breakdown |
| `GET` | `/api/v1/roots` | Distinct indexed root paths |
| `POST` | `/api/v1/scan` | Start background directory scan (validates path exists & is a dir) |
| `GET` | `/api/v1/scan/status` | Live / last-completed scan progress |
| `GET` | `/api/v1/files/duplicates` | Paginated duplicate clusters (strictly read-only) |
| `POST` | `/api/v1/files/duplicates/rehash` | Trigger full duplicate re-hash |
| `GET` | `/api/v1/files/duplicates/breakdown` | Hardlink-aware wasted bytes by extension & directory |
| `GET` | `/api/v1/files/stale` | Paginated stale files (`days`, `min_score`, `page`, `limit`) |
| `GET` | `/api/v1/files/stale/breakdown` | Stale storage by extension |
| `GET` | `/api/v1/files/browse?path=...` | Directory browser scoped strictly to indexed scan roots (`403` otherwise) |
| `GET` | `/api/v1/snapshots` | Latest N snapshots ordered chronologically (`limit`, optional `root`) |
| `GET` | `/api/v1/forecast` | Pure-Go ML growth forecast (`root`, `days`) |
| `GET` | `/api/v1/analysis` | Full report: `statfs` disk usage + stats + forecast + capacity + recommendations |
| `POST` | `/api/v1/actions` | Execute `trash` (XDG Trash) or `permanent` delete |
| `POST` | `/api/v1/actions/restore` | Restore trashed file (`?id=N` or `{"action_id": N}`) |
| `GET` | `/api/v1/actions/history` | Immutable cleanup audit trail (`limit`) |

---

## 2. Key Payload Specifications

### 2.1 Health — `GET /api/v1/health`
```json
{
  "service": "dentry-core",
  "status": "healthy",
  "transport": "unix",
  "version": "2.0.0",
  "timestamp": "2026-12-25T13:00:00Z"
}
```

### 2.2 Storage Stats — `GET /api/v1/stats`
```json
{
  "total_files": 109251,
  "total_bytes": 1582977845,
  "total_duplicates": 21810,
  "total_duplicate_files": 48210,
  "total_wasted_bytes": 166054115,
  "total_stale_files": 1240,
  "total_stale_bytes": 98234112,
  "total_snapshots": 12,
  "categories": [
    { "category": "user", "total_files": 108900, "total_bytes": 1506119748 },
    { "category": "system_log", "total_files": 150, "total_bytes": 32230320 },
    { "category": "temp", "total_files": 201, "total_bytes": 44627777 }
  ]
}
```

### 2.3 Scan — `POST /api/v1/scan` → `202 Accepted`
Request:
```json
{ "path": "/home/user/projects", "workers": 8, "no_prune": false, "full": false }
```
Response:
```json
{
  "status": "scanning",
  "target_path": "/home/user/projects",
  "started_at": "2026-12-25T13:00:00Z",
  "workers": 8
}
```
Returns `400` if `path` does not exist / is not a directory, and `409` if a scan is already running.

### 2.4 ML Forecast — `GET /api/v1/forecast?root=/home/user/projects&days=30`
```json
{
  "status": "ready",
  "root": "/home/user/projects",
  "model": "Linear Regression",
  "snapshots_used": 10,
  "snapshots_required": 5,
  "history_days": 9.0,
  "message": "Forecast generated using Linear Regression.",
  "mae_bytes": 12450112,
  "rmse_bytes": 15890210,
  "mape_percent": 1.4,
  "daily_growth_bytes": 104857600,
  "forecast_points": [
    {
      "date": "2026-12-26T13:00:00Z",
      "predicted_bytes": 1687835445,
      "lower_bound": 1656690633,
      "upper_bound": 1718980257
    }
  ]
}
```
When snapshot count or elapsed time is below the gate (`5` snapshots, `2` days), `status` is `"warming_up"` with a descriptive `message`.

### 2.5 Full Analysis — `GET /api/v1/analysis?root=...&days=365&stale_days=30`
Returns `{ "root", "disk", "stats", "forecast", "capacity", "recommendations" }`, where `disk` comes directly from `syscall.Statfs`.

### 2.6 Execute Action — `POST /api/v1/actions`
Request:
```json
{ "ids": [42, 98], "mode": "trash" }
```
Response (`200 OK`):
```json
{
  "success": true,
  "mode": "trash",
  "processed_count": 2,
  "freed_bytes": 104857600,
  "actions": [
    {
      "id": 101,
      "file_path": "/home/user/Downloads/video_final.mp4",
      "action_mode": "trash",
      "trashed_to_path": "/home/user/.local/share/Trash/files/video_final.mp4",
      "file_size": 52428800,
      "status": "completed",
      "performed_at": "2026-12-25T13:05:00Z"
    }
  ]
}
```
On validation/safety failure returns `422` with a structured JSON error object (never `null`).

### 2.7 Restore — `POST /api/v1/actions/restore`
Request: `{"action_id": 101}` (or `?id=101`).  
Response (`200 OK`):
```json
{
  "success": true,
  "message": "Successfully restored /home/user/Downloads/video_final.mp4",
  "restored_path": "/home/user/Downloads/video_final.mp4",
  "restored": {
    "id": 101,
    "file_path": "/home/user/Downloads/video_final.mp4",
    "action_mode": "trash",
    "status": "restored",
    "restored_at": "2026-12-25T13:06:00Z"
  }
}
```

---

## 3. Client Integration (`desktop/client.go`)

The Fyne v2 desktop client dials `cfg.SocketPath` via a custom `http.Transport.DialContext` returning a `unix` connection (`http://dentry/api/v1/...`). No TCP port is required in normal operation.

*(The legacy Python ML microservice and Wails web dashboard contract have been superseded by `internal/ml/` and `desktop/`.)*
