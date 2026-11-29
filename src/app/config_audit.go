package app

import (
	"database/sql"
	"log"
	"time"

	"github.com/apimgr/countries/src/auditlog"
)

func recordConfigAudit(logDir string, db *sql.DB, name string, keys []string, success bool) {
	severity, result := "info", "success"
	if !success {
		severity, result = "warn", "failure"
	}
	event := auditlog.Event{
		Time: time.Now().UTC(), Event: name, Category: "config", Severity: severity,
		Actor:   auditlog.Actor{Type: "system"},
		Details: map[string]any{"changed_keys": keys}, Result: result, Source: "config_file",
	}
	if name == "config.reload_rejected" {
		event.Details = map[string]any{"rejected_keys": keys}
	}
	if err := auditlog.WriteAndMirror(logDir, db, event, event.Time); err != nil {
		log.Printf("WARN: could not write configuration audit event %s", name)
	}
}
