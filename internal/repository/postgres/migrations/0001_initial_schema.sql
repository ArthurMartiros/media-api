-- 0001: users, media and access grants.
--
-- Applied by `media-api migrate up` inside a transaction together with its
-- schema_migrations row. Never edit an applied migration: add a new file.
--
-- Identifier columns use COLLATE "C" so that ORDER BY and the `id > $cursor`
-- keyset comparison use byte order, matching the in-memory adapter
-- (sort.Strings) and keeping page tokens stable regardless of the
-- database's default locale.

CREATE TABLE users (
    id           text COLLATE "C" PRIMARY KEY,
    email        text        NOT NULL DEFAULT '',
    display_name text        NOT NULL DEFAULT '',
    disabled     boolean     NOT NULL DEFAULT false,
    created_at   timestamptz NOT NULL DEFAULT now(),
    updated_at   timestamptz NOT NULL DEFAULT now(),
    -- id is the identity provider's `sub` claim (1-255 characters, as
    -- enforced by the JWT verifier).
    CONSTRAINT users_id_length CHECK (char_length(id) BETWEEN 1 AND 255),
    CONSTRAINT users_email_length CHECK (char_length(email) <= 320),
    CONSTRAINT users_display_name_length CHECK (char_length(display_name) <= 255)
);

CREATE TABLE media (
    id               text COLLATE "C" PRIMARY KEY,
    owner_id         text COLLATE "C" NOT NULL REFERENCES users (id) ON DELETE RESTRICT,
    title            text        NOT NULL,
    description      text        NOT NULL DEFAULT '',
    duration_seconds integer     NOT NULL DEFAULT 0,
    status           text        NOT NULL,
    manifest_path    text        NOT NULL,
    created_at       timestamptz NOT NULL DEFAULT now(),
    updated_at       timestamptz NOT NULL DEFAULT now(),
    -- Same allow-list as security.ValidMediaID: IDs are interpolated into
    -- CloudFront policy resources and cookie paths.
    CONSTRAINT media_id_format CHECK (id ~ '^[A-Za-z0-9][A-Za-z0-9_-]{0,63}$'),
    CONSTRAINT media_status_valid CHECK (status IN ('ready', 'processing', 'disabled')),
    CONSTRAINT media_duration_non_negative CHECK (duration_seconds >= 0),
    CONSTRAINT media_title_length CHECK (char_length(title) BETWEEN 1 AND 500),
    -- Coarse guard for security.ValidManifestPath (the application also
    -- validates every row it reads): relative, no dot segments, *.m3u8.
    CONSTRAINT media_manifest_path_format CHECK (
        char_length(manifest_path) BETWEEN 6 AND 256
        AND manifest_path ~ '^[A-Za-z0-9][A-Za-z0-9._/-]*\.m3u8$'
        AND manifest_path !~ '\.\.'
        AND manifest_path !~ '//'
        AND manifest_path !~ '/[^A-Za-z0-9]'
    )
);

-- Owned-media listing: WHERE owner_id = $1 AND id > $2 ORDER BY id.
CREATE INDEX media_owner_id_id_idx ON media (owner_id, id);

CREATE TABLE access_grants (
    user_id    text COLLATE "C" NOT NULL REFERENCES users (id) ON DELETE CASCADE,
    media_id   text COLLATE "C" NOT NULL REFERENCES media (id) ON DELETE CASCADE,
    -- NULL means the grant does not expire.
    expires_at timestamptz,
    created_at timestamptz NOT NULL DEFAULT now(),
    -- One grant per (user, media). The primary key also serves the
    -- granted-media listing: WHERE user_id = $1 AND media_id > $2 ORDER BY media_id.
    PRIMARY KEY (user_id, media_id)
);

-- Supports ON DELETE CASCADE from media and "who can see this media" lookups.
CREATE INDEX access_grants_media_id_idx ON access_grants (media_id);
