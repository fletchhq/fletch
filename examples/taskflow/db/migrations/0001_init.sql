CREATE TABLE users (
    id     INTEGER PRIMARY KEY,
    email  TEXT NOT NULL UNIQUE,
    handle TEXT NOT NULL UNIQUE
);

CREATE TABLE boards (
    id       INTEGER PRIMARY KEY,
    owner_id INTEGER NOT NULL REFERENCES users (id),
    name     TEXT NOT NULL
);

CREATE TABLE tasks (
    id          INTEGER PRIMARY KEY,
    board_id    INTEGER NOT NULL REFERENCES boards (id),
    assignee_id INTEGER REFERENCES users (id),
    title       TEXT NOT NULL,
    done        INTEGER NOT NULL DEFAULT 0,
    position    INTEGER NOT NULL DEFAULT 0,
    due_on      TEXT,
    seq         INTEGER NOT NULL DEFAULT 0
);

CREATE INDEX tasks_board_position ON tasks (board_id, position);
