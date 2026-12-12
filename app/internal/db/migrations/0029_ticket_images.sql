-- Issue #99: images attached to a ticket when it is submitted through the
-- portal. Bytes are sniffed on upload (png, jpeg, gif or webp only); the
-- submitter's file name is never stored. Agents of a run the ticket started
-- can look at them with the view_ticket_image tool.
CREATE TABLE ticket_images (
    id           INTEGER PRIMARY KEY,
    ticket_id    INTEGER NOT NULL REFERENCES tickets(id) ON DELETE CASCADE,
    position     INTEGER NOT NULL,          -- 1-based order within the ticket
    content_type TEXT NOT NULL,
    size         INTEGER NOT NULL,
    data         BLOB NOT NULL,
    created_at   DATETIME NOT NULL,
    UNIQUE (ticket_id, position)
);
