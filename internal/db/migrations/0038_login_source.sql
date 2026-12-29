-- Existing one-use challenges remain valid until completion or expiry.
-- Only public SSO starts use a source bucket. Admin checks stay separate.
ALTER TABLE portal_login_attempts ADD COLUMN source_bucket bytea;
