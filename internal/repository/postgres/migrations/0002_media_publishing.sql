-- 0002: media publishing lifecycle.
--
-- Adds the lifecycle states pending_upload, uploaded and failed, plus the
-- columns the publishing workflow records. Every rule here mirrors
-- repository.ValidateMedia / repository.ApplyTransition; the application
-- re-validates each row it reads, so these constraints are the second line
-- of defence, not the only one.
--
-- Existing rows stay valid: ready media is backfilled as published at its
-- creation time (the same default the dataset loaders apply), and no other
-- existing value changes. Applied in one transaction by `media-api migrate up`.

ALTER TABLE media
    -- Bucket-relative key of the uploaded source file; NULL until recorded.
    ADD COLUMN source_object_key text COLLATE "C",
    -- When the media first became ready; kept when it is later disabled.
    ADD COLUMN published_at      timestamptz,
    -- Why upload or processing failed; '' when not failed.
    ADD COLUMN failure_reason    text NOT NULL DEFAULT '';

UPDATE media SET published_at = created_at WHERE status = 'ready';

ALTER TABLE media
    DROP CONSTRAINT media_status_valid,
    ADD CONSTRAINT media_status_valid CHECK (
        status IN ('pending_upload', 'uploaded', 'processing', 'ready', 'failed', 'disabled')
    ),

    -- The manifest is unknown until the media has been packaged: it may be
    -- empty, but never for ready media. Otherwise the 0001 rules apply.
    DROP CONSTRAINT media_manifest_path_format,
    ADD CONSTRAINT media_manifest_path_format CHECK (
        manifest_path = ''
        OR (
            char_length(manifest_path) BETWEEN 6 AND 256
            AND manifest_path ~ '^[A-Za-z0-9][A-Za-z0-9._/-]*\.m3u8$'
            AND manifest_path !~ '\.\.'
            AND manifest_path !~ '//'
            AND manifest_path !~ '/[^A-Za-z0-9]'
        )
    ),
    ADD CONSTRAINT media_ready_has_manifest CHECK (status <> 'ready' OR manifest_path <> ''),

    -- Same allow-list as security.ValidObjectKey (segment length is checked
    -- by the application only).
    ADD CONSTRAINT media_source_object_key_format CHECK (
        source_object_key IS NULL
        OR (
            char_length(source_object_key) BETWEEN 1 AND 1024
            AND source_object_key ~ '^[A-Za-z0-9][A-Za-z0-9._-]*(/[A-Za-z0-9][A-Za-z0-9._-]*)*$'
            AND source_object_key !~ '\.\.'
        )
    ),
    ADD CONSTRAINT media_uploaded_has_source CHECK (status <> 'uploaded' OR source_object_key IS NOT NULL),

    ADD CONSTRAINT media_failure_reason_format CHECK (
        char_length(failure_reason) <= 1000
        AND failure_reason !~ '[\u0001-\u001f\u007f-\u009f]'
    ),
    ADD CONSTRAINT media_failed_has_reason CHECK (status <> 'failed' OR btrim(failure_reason) <> ''),
    ADD CONSTRAINT media_failure_reason_status CHECK (failure_reason = '' OR status IN ('failed', 'disabled')),

    ADD CONSTRAINT media_published_at_status CHECK (published_at IS NULL OR status IN ('ready', 'disabled'));

-- One source object belongs to at most one media item. NULLs are distinct,
-- so items without a source do not collide.
CREATE UNIQUE INDEX media_source_object_key_key ON media (source_object_key);
