CREATE EXTENSION if not exists citext;
CREATE EXTENSION if not exists hstore;

create table stations
(
    id                uuid                               not null primary key,
    identifier        varchar                            not null,
    name              varchar                            not null,
    ip_addr           varchar     default ''             not null,
    location          jsonb       default 'null'         not null,
    partner           jsonb       default 'null'         not null,
    status            varchar     default 'Disconnected' not null,
    status_changed_at timestamptz default 'epoch'        not null,
    cameras           jsonb       default 'null'         not null,
    upstream          boolean     default false          not null,
    deleted_at        timestamptz,
    client_log_id     uuid,
    acked_data_seq    bigint      default 0              not null,
    acked_status_seq  bigint      default 0              not null,
    sync_token        varchar     default ''             not null
);
create index on stations (deleted_at);

create table devices
(
    station_id       uuid                        not null references stations on delete cascade,
    name             varchar                     not null,
    specs            jsonb       default 'null'  not null,
    last_maintenance timestamptz default 'epoch' not null,
    primary key (station_id, name)
);

create table items
(
    id                integer generated always as identity primary key,
    station_id        uuid                        not null references stations on delete cascade,
    name              varchar                     not null,
    type              varchar     default ''      not null,
    device_name       varchar,
    status            varchar     default ''      not null,
    status_changed_at timestamptz default 'epoch' not null,
    available         hstore      default ''      not null,
    deleted_at        timestamptz,
    unique (station_id, name)
);
create index items_active_station_idx on items (station_id) where deleted_at is null;

create table item_data
(
    item_id     integer          not null references items (id) on delete cascade,
    recorded_at timestamptz      not null,
    value       double precision not null,
    seq         bigint generated always as identity,
    primary key (item_id, recorded_at)
);
create unique index item_data_seq_idx on item_data (seq);

create table status_events
(
    seq        bigint generated always as identity primary key,
    station_id uuid        not null references stations (id) on delete cascade,
    item_name  varchar     not null default '',
    changed_at timestamptz not null,
    status     varchar     not null,
    detail     text        not null default '',
    unique (station_id, item_name, changed_at, status)
);
create index status_events_changed_at_idx on status_events (changed_at desc, seq desc);
create index status_events_lookup_idx on status_events (station_id, item_name, changed_at desc, seq desc);

create table sync_state
(
    id             integer primary key check (id = 1),
    log_id         uuid   not null,
    config_version bigint not null default 1
);

create table device_record
(
    id               uuid                      not null primary key,
    station_id       uuid                      not null references stations on delete cascade,
    device_name      varchar                   not null,
    record           text                      not null,
    created_at       timestamptz default now() not null,
    updated_at       timestamptz default now() not null,
    upstream_version integer     default 1     not null,
    version          integer     default 1     not null
);

create table upstreams
(
    id            serial           not null primary key,
    username      varchar          not null,
    password      varchar          not null,
    url           varchar          not null,
    log_id        uuid,
    data_cursor   bigint default 0 not null,
    status_cursor bigint default 0 not null,
    unique (username, url)
);

create table upstream_stations
(
    upstream_id integer not null references upstreams on delete cascade,
    station_id  uuid    not null references stations on delete cascade,
    primary key (upstream_id, station_id)
);

create table upstream_sync_scopes
(
    upstream_id   integer not null references upstreams on delete cascade,
    station_id    uuid    not null,
    item_name     varchar not null default '',
    status_synced boolean not null default false,
    data_synced   boolean not null default false,
    primary key (upstream_id, station_id, item_name)
);

create table users
(
    username      varchar                not null primary key,
    password_hash text     default ''    not null,
    role          smallint default 0     not null,
    email         citext   default ''    not null,
    live_camera   boolean  default false not null
);

create table permissions_item_data
(
    username   varchar not null references users (username) on delete cascade,
    station_id uuid    not null,
    item_name  varchar not null,
    primary key (username, station_id, item_name)
);

create table permissions_camera_status
(
    username    varchar not null references users (username) on delete cascade,
    station_id  uuid    not null,
    camera_name varchar not null,
    primary key (username, station_id, camera_name)
);

insert into users(username, role, live_camera, password_hash)
VALUES ('tgm-admin', 2, true, '$argon2id$v=19$m=7168,t=5,p=1$1AiO4aIwfRRNwUCPyXDPcQ$0MBbcUwAFanJZFmEim7vOH6V0WNJ4sRgU+OW5Z1rDFU');

create table station_info_gloss_all
(
    id                integer          not null,
    name              varchar          not null,
    country           varchar          not null,
    latitude          double precision not null,
    longitude         double precision not null,
    latest_psmsl      varchar          not null,
    latest_psmsl_rlr  varchar          not null,
    latest_bodc       varchar          not null,
    latest_sonel      varchar          not null,
    latest_jasl       varchar          not null,
    latest_uhslc_fast varchar          not null,
    latest_vliz       varchar          not null
);

create table station_sea_level
(
    code  varchar          not null,
    lat   double precision not null,
    lon   double precision not null,
    level double precision not null
);
