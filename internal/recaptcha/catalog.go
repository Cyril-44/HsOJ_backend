// Package recaptcha owns the public, non-secret API verification catalog.
package recaptcha

import (
	"regexp"
	"strings"
)

type Operation struct {
	ID             string   `json:"id"`
	Group          string   `json:"group"`
	Action         string   `json:"action"`
	Version        int      `json:"version"`
	Methods        []string `json:"methods"`
	Pattern        string   `json:"pattern"`
	DefaultEnabled bool     `json:"defaultEnabled"`
	re             *regexp.Regexp
}

func op(id, group, action, methods, pattern string, enabled bool) Operation {
	version := 3
	if id == "login" || id == "register" {
		version = 2
	}
	pattern = "^" + pattern + "$"
	return Operation{id, group, action, version, strings.Split(methods, ","), pattern, enabled, regexp.MustCompile(pattern)}
}

// First match wins. Specific operations precede broader resource rules.
var Catalog = []Operation{
	op("login", "account", "auth", "POST", "/auth/login", true),
	op("register", "account", "auth", "POST", "/auth/register", true),
	op("profile_update", "account", "auth", "PATCH,POST", "/auth/profile(/.*)?", true),
	op("favorite_read", "read", "read", "GET", "/favorites(/status)?", false),
	op("favorite_write", "content", "content_publish", "PUT", "/favorites", false),
	op("preferences_update", "account", "auth", "PATCH", "/auth/preferences", true),
	op("email_change", "account", "auth", "PATCH", "/auth/email", true),
	op("password_change", "account", "auth", "PATCH", "/auth/password", true),
	op("file_preview", "files", "file_read", "GET", "/(problems/[^/]+/testdata/files/[^/]+/preview|submissions/[^/]+/revisions/[^/]+/cases/[^/]+/previews)", true),
	op("file_share_download", "files", "file_download", "POST", "/file-shares/[^/]+/download", true),
	op("file_download", "files", "file_download", "GET,POST", "/(files/[^/]+/raw|files/download-batch|submissions/[^/]+/revisions/[^/]+/cases/[^/]+/testdata/(input|answer))", true),
	op("problem_files", "files", "problem_write", "POST,PATCH,DELETE", "/problems/[^/]+/files(/.*)?", true),
	op("file_upload", "files", "file_write", "POST", "/files(/(upload|import))?", true),
	op("drive_write", "files", "file_write", "POST,PATCH,PUT,DELETE", "/drives/.*", true),
	op("drive_read", "files", "read", "GET", "/drives/.*", false),
	op("problem_list", "search", "search", "GET", "/(problems|problem-banks|tags)", true),
	op("user_search", "search", "search", "GET", "/(users|users/search|admin/users(/.*)?)", true),
	op("team_list", "search", "search", "GET", "/teams", true),
	op("domain_list", "search", "search", "GET", "/domains", true),
	op("contest_list", "search", "search", "GET", "/contests", true),
	op("content_list", "search", "search", "GET", "/(posts|discussions)", true),
	op("paste_list", "search", "search", "GET", "/pastes", true),
	op("paste_read", "read", "read", "GET", "/pastes/.*", true),
	op("paste_write", "content", "content_publish", "POST,PATCH,DELETE", "/pastes(/.*)?", true),
	op("chat_write", "content", "content_publish", "POST", "/chat/messages", false),
	op("team_invitation_accept", "teams", "team_write", "POST", "/team-invitations/[^/]+/accept", true),
	op("resource_list", "search", "search", "GET", "/(problems|posts|discussions|teams|domains|contests)/.*/(search|members|users|comments|posts|files)", true),
	op("registry_read", "read", "read", "GET", "/(languages|problem-types|workspaces)", false),
	op("problem_read", "read", "read", "GET", "/problems/.*", true),
	op("problem_set_read", "read", "read", "GET", "/problem-sets(/.*)?", false),
	op("problem_set_write", "problems", "problem_write", "POST,PATCH", "/problem-sets(/.*)?", true),
	op("content_read", "read", "read", "GET", "/(posts|discussions)/.*", true),
	op("comment_history", "read", "read", "GET", "/(comments|discussion-posts)/.*", false),
	op("user_read", "read", "read", "GET", "/users/.*", true),
	op("team_read", "read", "read", "GET", "/teams/.*", true),
	op("domain_read", "read", "read", "GET", "/domains/.*", true),
	op("contest_read", "read", "read", "GET", "/contests/.*", true),
	op("submission_read", "read", "read", "GET", "/submissions(/.*)?", false),
	op("translation_read", "read", "read", "GET", "/translate/.*", false),
	op("temporary_fork", "judge", "submission", "POST", "/submissions/[^/]+/fork", true),
	op("temporary_files", "judge", "submission", "POST", "/submissions/temporary/files", true),
	op("submission_create", "judge", "submission", "POST", "/submissions(/temporary)?", true),
	op("submission_rejudge", "judge", "submission", "POST", "/(submissions|problems)/[^/]+/rejudge", true),
	op("submission_sharing", "judge", "submission", "PATCH", "/submissions/[^/]+/sharing", true),
	op("contest_submit", "judge", "contest_submission", "POST", "/contests/[^/]+/submit", true),
	op("ide_run", "judge", "submission", "POST", "/problems/[^/]+/ide/run", false),
	op("problem_translate", "problems", "problem_write", "POST", "/problems/[^/]+/translate", false),
	op("problem_create", "problems", "problem_write", "POST", "/problems", true),
	op("problem_grants", "admin", "problem_write", "POST,PATCH,DELETE", "/problems/[^/]+/acl(/.*)?", true),
	op("problem_edit", "problems", "problem_write", "PATCH,POST,DELETE", "/problems/[^/]+(/.*)?", true),
	op("bank_create", "problems", "problem_write", "POST", "/problem-banks", true),
	op("bank_update", "admin", "admin", "PATCH", "/admin/problem-banks/[^/]+", true),
	op("comment_write", "content", "comment_publish", "POST,PATCH,DELETE", "/(posts/[^/]+/comments|comments/.*)", true),
	op("post_write", "content", "content_publish", "POST,PATCH,DELETE", "/posts(/.*)?", true),
	op("discussion_write", "content", "discussion_publish", "POST,PATCH,DELETE", "/discussions(/.*)?", true),
	op("floor_write", "content", "discussion_publish", "POST,PATCH,DELETE", "/discussion-posts/.*", true),
	op("team_join", "teams", "team_join", "POST", "/teams/join-by-uuid", true),
	op("team_manage", "teams", "team_write", "POST,PATCH,DELETE", "/teams(/.*)?", true),
	op("contest_invitation_accept", "teams", "contest_submission", "POST", "/contest-invitations/[^/]+/accept", true),
	op("contest_manage", "teams", "contest_submission", "POST,PATCH,DELETE", "/contests(/.*)?", true),
	op("permission_update", "admin", "domain_admin", "POST", "/domains/[^/]+/admin/users/batch-permissions", true),
	op("domain_profile", "teams", "domain_admin", "PATCH", "/domains/[^/]+/profile", true),
	op("user_manage", "admin", "admin", "PATCH", "/admin/users/.*", true),
	op("login_settings", "admin", "admin", "PATCH,POST", "/admin/auth/settings(/.*)?", true),
	op("recaptcha_settings", "admin", "admin", "PUT,POST", "/admin/recaptcha(/.*)?", true),
	op("file_import_domains_settings", "admin", "admin", "PUT,POST", "/admin/file-import-domains(/.*)?", true),
	op("operation_rollback", "admin", "admin", "POST", "/admin/operations/[^/]+/rollback", true),
	op("llm_settings", "admin", "admin", "POST,PUT", "/admin/llm(/.*)?", false),
	op("translation_manage", "admin", "admin", "POST,PUT", "/admin/translate/.*", false),
	op("trash_restore", "admin", "admin", "POST", "/admin/trash/[^/]+/[^/]+/restore", true),
	op("admin_read", "admin", "read", "GET", "/admin(/.*)?", false),
}
var Groups = []string{"account", "search", "read", "problems", "judge", "files", "content", "teams", "admin"}

func Match(method, path string) *Operation {
	// Session bootstrap, streaming and public bootstrap stay outside CAPTCHA.
	if path == "/domains/0" || strings.HasSuffix(path, "/me") || strings.HasSuffix(path, "/scoreboard") || strings.HasSuffix(path, "/events") {
		return nil
	}
	for i := range Catalog {
		o := &Catalog[i]
		for _, m := range o.Methods {
			if m == strings.ToUpper(method) && o.re.MatchString(path) {
				return o
			}
		}
	}
	return nil
}
func Defaults() map[string]bool {
	m := map[string]bool{}
	for _, o := range Catalog {
		m[o.ID] = o.DefaultEnabled
	}
	return m
}
