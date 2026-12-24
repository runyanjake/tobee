package api

import (
	"log/slog"
	"net/http"
	"net/url"
	"regexp"
	"strings"
)

// Least privilege for what the bot calls: View Channels 1024, Send Messages 2048,
// Add Reactions 64, Read Message History 65536, Send Messages in Threads 274877906944.
const discordInstallPermissions = "274877975616"

var snowflake = regexp.MustCompile(`^[0-9]{17,20}$`)

func validApplicationID(raw string) string {
	id := strings.TrimSpace(raw)
	if id == "" {
		return ""
	}
	if !snowflake.MatchString(id) {
		slog.Warn("api: invalid DISCORD_APPLICATION_ID; install link disabled", "value", id)
		return ""
	}
	return id
}

func discordInstallURL(appID string) string {
	return "https://discord.com/oauth2/authorize?client_id=" + url.QueryEscape(appID) +
		"&scope=bot&permissions=" + discordInstallPermissions
}

// TODO: authenticate web→backend requests (for example a shared-secret header)
// before serving anything user-scoped. Until then the API is reachable only on
// the internal Docker network tobee and serves only non-user data.
func (s *Server) discordInstall(w http.ResponseWriter, r *http.Request) {
	if s.appID == "" {
		writeError(w, http.StatusNotFound, "discord_not_configured")
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{
		"application_id": s.appID,
		"install_url":    discordInstallURL(s.appID),
	})
}
