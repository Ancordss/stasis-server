# SQLite (pure Go) for Server state

The Server persists state and metadata in an embedded SQLite database (`modernc.org/sqlite`, no CGO) inside `data_dir`; Docker remains the source of truth for Instances (labels + inspection/reconciliation) and App blobs live on disk deduplicated by SHA-256. It is chosen over a `state.json` because it allows queries, versioned migrations and App/session metadata without loading everything into memory, at the cost of a single embedded dependency and a persistent volume.
