CREATE TABLE handover_batches (
    id TEXT PRIMARY KEY,
    token_hash TEXT UNIQUE,
    created_at INTEGER NOT NULL,
    manifest BLOB NOT NULL
);

CREATE TABLE handover_nodes (
    node_id TEXT PRIMARY KEY REFERENCES nodes(id),
    batch_id TEXT NOT NULL REFERENCES handover_batches(id)
);

CREATE TABLE handover_projects (
    project_id TEXT PRIMARY KEY REFERENCES projects(id) ON DELETE CASCADE,
    batch_id TEXT NOT NULL REFERENCES handover_batches(id)
);
