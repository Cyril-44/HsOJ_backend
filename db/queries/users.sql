-- name: GetUserByID :one
SELECT id, email, username, display_name, preferred_locale, role, default_code_open
FROM auth.users
WHERE id = $1;
