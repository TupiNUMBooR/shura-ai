CREATE TABLE IF NOT EXISTS users (
    id INTEGER PRIMARY KEY,
    gateway_id TEXT NOT NULL,
    external_id TEXT NOT NULL,
    created_at INTEGER NOT NULL,
    UNIQUE (gateway_id, external_id)
);
CREATE TABLE IF NOT EXISTS chats (
    id INTEGER PRIMARY KEY,
    gateway_id TEXT NOT NULL,
    external_id TEXT NOT NULL,
    user_id INTEGER NOT NULL REFERENCES users(id),
    dialog_no INTEGER NOT NULL DEFAULT 1,
    armed INTEGER NOT NULL DEFAULT 0,
    no_credit_notice INTEGER NOT NULL DEFAULT 0,
    ai_failures INTEGER NOT NULL DEFAULT 0,
    retry_at INTEGER NOT NULL DEFAULT 0,
    generating_at INTEGER,
    created_at INTEGER NOT NULL,
    UNIQUE (gateway_id, external_id)
);
CREATE TABLE IF NOT EXISTS dialogs (
    chat_id INTEGER NOT NULL REFERENCES chats(id),
    dialog_no INTEGER NOT NULL,
    created_at INTEGER NOT NULL,
    closed_at INTEGER,
    PRIMARY KEY (chat_id, dialog_no)
);
CREATE INDEX IF NOT EXISTS dialogs_cleanup ON dialogs(closed_at);
CREATE TABLE IF NOT EXISTS messenger_inbox (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    gateway_id TEXT NOT NULL,
    event_id TEXT NOT NULL,
    chat_id INTEGER REFERENCES chats(id),
    event_type TEXT NOT NULL,
    raw_json BLOB NOT NULL,
    files_json TEXT NOT NULL,
    wakes_ai INTEGER NOT NULL DEFAULT 0,
    received_at INTEGER NOT NULL,
    processed_at INTEGER,
    UNIQUE (gateway_id, event_id)
);
CREATE INDEX IF NOT EXISTS inbox_pending ON messenger_inbox(chat_id, id) WHERE processed_at IS NULL;
CREATE INDEX IF NOT EXISTS inbox_cleanup ON messenger_inbox(received_at);
CREATE TABLE IF NOT EXISTS ai_input (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    chat_id INTEGER NOT NULL,
    dialog_no INTEGER NOT NULL,
    source_inbox_id INTEGER UNIQUE,
    reply_to_ai_input_id INTEGER UNIQUE,
    role TEXT NOT NULL CHECK (role IN ('user','assistant')),
    state TEXT NOT NULL CHECK (state IN ('preparing','ready','in_history','skipped')),
    prep_json TEXT NOT NULL DEFAULT '{}',
    input_json BLOB,
    cost_nano INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    FOREIGN KEY (chat_id, dialog_no) REFERENCES dialogs(chat_id, dialog_no) ON DELETE CASCADE
);
CREATE INDEX IF NOT EXISTS ai_dialog ON ai_input(chat_id, dialog_no, id);
CREATE TABLE IF NOT EXISTS messenger_outbox (
    id INTEGER PRIMARY KEY AUTOINCREMENT,
    chat_id INTEGER NOT NULL REFERENCES chats(id),
    message_key TEXT NOT NULL UNIQUE,
    body BLOB NOT NULL,
    status TEXT NOT NULL DEFAULT 'pending',
    attempts INTEGER NOT NULL DEFAULT 0,
    retry_at INTEGER NOT NULL DEFAULT 0,
    result_json BLOB,
    created_at INTEGER NOT NULL,
    finished_at INTEGER
);
CREATE INDEX IF NOT EXISTS outbox_pending ON messenger_outbox(chat_id,id) WHERE status='pending';
CREATE INDEX IF NOT EXISTS outbox_cleanup ON messenger_outbox(created_at);
CREATE TABLE IF NOT EXISTS orders (
    id TEXT PRIMARY KEY,
    source_event_id TEXT NOT NULL,
    chat_id INTEGER NOT NULL REFERENCES chats(id),
    user_id INTEGER NOT NULL REFERENCES users(id),
    credits INTEGER NOT NULL,
    amount_kopecks INTEGER NOT NULL,
    status TEXT NOT NULL DEFAULT 'new',
    payment_id TEXT UNIQUE,
    create_json BLOB,
    payment_json BLOB,
    attempts INTEGER NOT NULL DEFAULT 0,
    retry_at INTEGER NOT NULL DEFAULT 0,
    receipt_status TEXT NOT NULL DEFAULT 'waiting',
    receipt_attempts INTEGER NOT NULL DEFAULT 0,
    receipt_json BLOB,
    created_at INTEGER NOT NULL,
    finished_at INTEGER,
    UNIQUE (chat_id, source_event_id)
);
CREATE INDEX IF NOT EXISTS orders_pending ON orders(retry_at) WHERE status='new' OR receipt_status='pending';
CREATE TABLE IF NOT EXISTS credit_entries (
    id INTEGER PRIMARY KEY,
    user_id INTEGER NOT NULL REFERENCES users(id),
    kind TEXT NOT NULL,
    source_key TEXT NOT NULL,
    delta INTEGER NOT NULL,
    cost_nano INTEGER NOT NULL DEFAULT 0,
    created_at INTEGER NOT NULL,
    UNIQUE (kind,source_key)
);
CREATE INDEX IF NOT EXISTS credits_by_user ON credit_entries(user_id);
