-- 0003: declared upload and verified source object metadata.
--
-- Declared by the client when an upload is created (kept afterwards):
--   upload_content_type, upload_size_bytes
-- Reported by object storage when the upload is verified
-- (pending_upload -> uploaded), persisted atomically with that transition:
--   source_version_id, source_etag, source_size_bytes, source_content_type
--
-- Every rule mirrors repository.ValidateMedia; the application re-validates
-- each row it reads. Empty strings and 0 mean "not set". Rows that predate
-- the upload workflow (seeded or legacy ready, processing and disabled
-- media) keep all six columns empty: no version ID, ETag or size is ever
-- invented for them.
--
-- The content-type list matches config.UploadContentTypes(); a test checks
-- that the two stay identical.

ALTER TABLE media
    ADD COLUMN upload_content_type text   NOT NULL DEFAULT '',
    ADD COLUMN upload_size_bytes   bigint NOT NULL DEFAULT 0,
    ADD COLUMN source_version_id   text COLLATE "C" NOT NULL DEFAULT '',
    ADD COLUMN source_etag         text COLLATE "C" NOT NULL DEFAULT '',
    ADD COLUMN source_size_bytes   bigint NOT NULL DEFAULT 0,
    ADD COLUMN source_content_type text   NOT NULL DEFAULT '';

-- Before 0003, pending_upload and uploaded rows could only be written by
-- builds without an upload workflow (no API created them). They have no
-- declaration or verified source and cannot satisfy the new rules, so they
-- are moved to failed - an allowed lifecycle transition - with an explicit
-- reason, instead of being given fabricated metadata. Existing ready,
-- processing, failed and disabled rows are not modified.
UPDATE media
   SET status = 'failed',
       failure_reason = CASE status
           WHEN 'pending_upload' THEN 'upload was created without a declared content type and size (migration 0003)'
           ELSE 'upload was recorded without verified source metadata (migration 0003)'
       END,
       updated_at = now()
 WHERE status IN ('pending_upload', 'uploaded');

ALTER TABLE media
    -- Declaration: both or neither, supported type, positive size within the
    -- largest single-PUT upload (5 GiB). Pending uploads must declare.
    ADD CONSTRAINT media_upload_declaration_pair CHECK ((upload_content_type = '') = (upload_size_bytes = 0)),
    ADD CONSTRAINT media_upload_content_type_valid CHECK (
        upload_content_type IN ('', 'video/mp4', 'video/quicktime', 'video/webm')
    ),
    ADD CONSTRAINT media_upload_size_range CHECK (upload_size_bytes BETWEEN 0 AND 5368709120),
    ADD CONSTRAINT media_pending_has_declaration CHECK (status <> 'pending_upload' OR upload_content_type <> ''),
    -- Nothing is uploaded or verified while pending: the key and verified
    -- source are recorded by pending_upload -> uploaded and cleared on retry.
    ADD CONSTRAINT media_pending_has_no_source CHECK (
        status <> 'pending_upload'
        OR (source_object_key IS NULL
            AND source_version_id = ''
            AND source_etag = ''
            AND source_size_bytes = 0
            AND source_content_type = '')
    ),

    -- Verified source: ETag, size and content type together; a version ID
    -- only with them. ETags and version IDs are 1-1024 printable ASCII
    -- characters without spaces.
    ADD CONSTRAINT media_source_verified_complete CHECK (
        (source_etag = '') = (source_size_bytes = 0)
        AND (source_etag = '') = (source_content_type = '')
        AND (source_version_id = '' OR source_etag <> '')
    ),
    ADD CONSTRAINT media_source_etag_format CHECK (
        char_length(source_etag) <= 1024 AND source_etag !~ '[^\x21-\x7e]'
    ),
    ADD CONSTRAINT media_source_version_id_format CHECK (
        char_length(source_version_id) <= 1024 AND source_version_id !~ '[^\x21-\x7e]'
    ),
    ADD CONSTRAINT media_source_size_range CHECK (source_size_bytes BETWEEN 0 AND 5368709120),
    ADD CONSTRAINT media_source_content_type_valid CHECK (
        source_content_type IN ('', 'video/mp4', 'video/quicktime', 'video/webm')
    ),
    -- A verified source belongs to a recorded key and matches the
    -- declaration it was uploaded for.
    ADD CONSTRAINT media_source_verified_has_key CHECK (source_etag = '' OR source_object_key IS NOT NULL),
    ADD CONSTRAINT media_source_matches_declaration CHECK (
        source_etag = ''
        OR (upload_content_type <> ''
            AND source_size_bytes = upload_size_bytes
            AND source_content_type = upload_content_type)
    ),
    -- Uploaded media always has a verified source. The version ID is not
    -- required here because unversioned local emulators are allowed; the
    -- application requires it unless the caller explicitly opts out.
    ADD CONSTRAINT media_uploaded_verified CHECK (status <> 'uploaded' OR source_etag <> '');
