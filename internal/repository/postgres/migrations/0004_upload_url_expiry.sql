-- 0004: expiry of the latest upload URL issued for a pending upload.
--
-- upload_url_expires_at is set when an upload is created and raised (never
-- lowered) each time a new upload URL is issued. Stale-upload cleanup
-- expires a pending upload only once this time plus a grace period has
-- passed, so a record is never failed while a URL issued for it can still
-- be used. It is kept after the media leaves pending_upload, for diagnosis.
--
-- Legacy pending uploads (created before this migration) have no recorded
-- expiry. They are initialised conservatively to the migration time plus
-- the longest possible URL lifetime (S3_UPLOAD_URL_TTL_SECONDS maximum,
-- 3600 seconds), so any URL issued before the upgrade is covered and none
-- of them is expired on the basis of created_at alone.

ALTER TABLE media ADD COLUMN upload_url_expires_at timestamptz;

UPDATE media
   SET upload_url_expires_at = now() + interval '3600 seconds'
 WHERE status = 'pending_upload' AND upload_url_expires_at IS NULL;

ALTER TABLE media
    -- Every pending upload knows when its latest URL expires.
    ADD CONSTRAINT media_pending_has_url_expiry CHECK (status <> 'pending_upload' OR upload_url_expires_at IS NOT NULL),
    -- Only uploads (declared media) have URLs, issued after creation.
    ADD CONSTRAINT media_upload_url_expiry_valid CHECK (
        upload_url_expires_at IS NULL
        OR (upload_content_type <> '' AND upload_url_expires_at > created_at)
    );

-- Cleanup scans pending uploads in expiry order.
CREATE INDEX media_pending_upload_url_expiry_idx
    ON media (upload_url_expires_at, id) WHERE status = 'pending_upload';
