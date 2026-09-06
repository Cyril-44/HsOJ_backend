-- name: GetUserByID :one
SELECT id, email, username, display_name, preferred_locale
FROM auth.users
WHERE id = $1;
