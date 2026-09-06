-- Existing early-development databases may contain reCAPTCHA policy prefixes
-- from before public API paths were moved to the root.
DELETE FROM auth.recaptcha_policies AS old
USING auth.recaptcha_policies AS current
WHERE old.route_prefix ~ '^/api/v[0-9]+/'
  AND current.route_prefix = regexp_replace(old.route_prefix, '^/api/v[0-9]+', '');

UPDATE auth.recaptcha_policies
SET route_prefix = regexp_replace(route_prefix, '^/api/v[0-9]+', '')
WHERE route_prefix ~ '^/api/v[0-9]+/';
