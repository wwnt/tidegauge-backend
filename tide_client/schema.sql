create table if not exists items
(
    id                integer primary key,
    name              text    not null unique,
    status            text    not null default '',
    status_changed_at integer not null default 0
);

create table if not exists item_data
(
    seq         integer primary key,
    item_id     integer not null references items (id),
    recorded_at integer not null,
    value       real    not null
);
create index if not exists item_data_recorded_at_idx on item_data (recorded_at);

create table if not exists status_events
(
    seq        integer primary key,
    item_id    integer not null references items (id),
    changed_at integer not null,
    status     text    not null,
    detail     text    not null default ''
);
create index if not exists status_events_changed_at_idx on status_events (changed_at);

create table if not exists sync_state
(
    id               integer primary key check (id = 1),
    client_log_id    text    not null,
    server_log_id    text    not null default '',
    acked_data_seq   integer not null default 0,
    acked_status_seq integer not null default 0
);
