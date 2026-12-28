package database

import (
	"regexp"
	"strconv"
	"strings"
)

var serverDatabaseIdentifiers = map[string]struct{}{
	"api_tokens": {}, "app_secrets": {}, "audit_log": {}, "backups": {},
	"captcha_challenges": {}, "health_request_hours": {},
	"health_request_stats": {}, "ip_blocks": {}, "owners": {}, "pgp_keys": {}, "rate_limits": {}, "token_view_nonces": {},
	"scheduler_history": {}, "scheduler_tasks": {}, "security_reports": {}, "security_thanks": {}, "server_state": {}, "update_check_state": {},
	"idx_api_tokens_active": {}, "idx_api_tokens_hash": {}, "idx_api_tokens_owner": {},
	"idx_api_tokens_prefix": {}, "idx_api_tokens_primary": {}, "idx_api_tokens_public_id": {}, "idx_api_tokens_token_hash": {},
	"idx_audit_actor_ip": {}, "idx_audit_category": {}, "idx_audit_target": {},
	"idx_audit_timestamp": {}, "idx_backups_created": {}, "idx_captcha_challenges_expires": {},
	"idx_health_request_hours": {}, "idx_ip_blocks_expiry": {}, "idx_owners_last_seen": {},
	"idx_pgp_keys_expiry": {}, "idx_rate_limits_window": {}, "idx_scheduler_history_started": {},
	"idx_scheduler_history_task": {}, "idx_scheduler_tasks_enabled": {},
	"idx_security_reports_status": {}, "idx_security_thanks_disclosed": {},
}

// DatabaseIdentifier is the sole owner of table and index names across local
// SQLite and all remote database drivers.
func DatabaseIdentifier(driverName, identifier string) string {
	driverName = normalizeDatabaseDriver(driverName)
	if driverName != "libsql" && driverName != "pgx" && driverName != "mysql" && driverName != "sqlserver" || strings.HasPrefix(identifier, "srv_") {
		return identifier
	}
	if _, ok := serverDatabaseIdentifiers[strings.ToLower(identifier)]; !ok {
		return identifier
	}
	return "srv_" + identifier
}

type sqlToken struct {
	start int
	end   int
	kind  byte
}

// rewriteRemoteSQL maps known table and index identifiers without changing
// literals, comments, column names, aliases, or other SQL text.
func rewriteRemoteSQL(query string) string {
	return rewriteSQLForDialect(query, "libsql")
}

func rewriteSQLForDialect(query, dialect string) string {
	if rewritten, ok := rewriteTableInfoQuery(query, dialect); ok {
		return rewritten
	}
	tokens := tokenizeSQL(query)
	if len(tokens) == 0 {
		return query
	}
	var replacements []sqlReplacement
	parameterIndex := 0
	expectTable := false
	expectIndex := false
	createIndex := false
	createTrigger := false
	for index := range tokens {
		token := tokens[index]
		value := query[token.start:token.end]
		if token.kind == '?' && (dialect == "pgx" || dialect == "sqlserver") {
			parameterIndex++
			placeholder := "$" + strconv.Itoa(parameterIndex)
			if dialect == "sqlserver" {
				placeholder = "@p" + strconv.Itoa(parameterIndex)
			}
			replacements = append(replacements, sqlReplacement{token.start, token.end, placeholder})
			continue
		}
		if token.kind == 's' && expectTable {
			if len(value) >= 2 {
				quote := value[0]
				name := value[1 : len(value)-1]
				mapped := DatabaseIdentifier(dialect, name)
				if mapped != name {
					replacements = append(replacements, sqlReplacement{token.start, token.end, string(quote) + mapped + string(quote)})
				}
			}
			expectTable = false
			continue
		}
		if token.kind != 'w' && token.kind != 'q' {
			if token.kind == ';' {
				createIndex = false
				createTrigger = false
			}
			continue
		}
		lower := strings.ToLower(unquoteSQLIdentifier(value))
		if expectTable || expectIndex {
			if lower == "pragma_table_info" {
				expectTable = true
				continue
			}
			if isSQLKeyword(lower) {
				continue
			}
			mapped := DatabaseIdentifier(dialect, unquoteSQLIdentifier(value))
			if mapped != unquoteSQLIdentifier(value) {
				if dialect == "sqlserver" && expectTable && token.kind == 'w' {
					mapped = "dbo." + mapped
				}
				replacements = append(replacements, sqlReplacement{token.start, token.end, quoteSQLIdentifier(value, mapped)})
			}
			expectTable = false
			if expectIndex {
				createIndex = true
			}
			expectIndex = false
			continue
		}
		if dialect == "sqlserver" && lower == "key" && token.kind == 'w' {
			if index > 0 && strings.EqualFold(unquoteSQLIdentifier(query[tokens[index-1].start:tokens[index-1].end]), "primary") {
				continue
			}
			replacements = append(replacements, sqlReplacement{token.start, token.end, "[key]"})
			continue
		}
		if dialect == "mysql" && lower == "key" && token.kind == 'w' {
			if index > 0 && strings.EqualFold(unquoteSQLIdentifier(query[tokens[index-1].start:tokens[index-1].end]), "primary") {
				continue
			}
			replacements = append(replacements, sqlReplacement{token.start, token.end, "`key`"})
			continue
		}
		switch lower {
		case "from", "join", "into", "update", "references", "table":
			expectTable = true
		case "on":
			if createIndex || createTrigger {
				expectTable = true
			}
		case "index":
			expectIndex = true
		case "trigger":
			createTrigger = true
		case "table_info", "pragma_table_info":
			expectTable = true
		}
	}
	if len(replacements) == 0 {
		return translateRemoteSQL(query, dialect)
	}
	var result strings.Builder
	result.Grow(len(query) + len(replacements)*4)
	position := 0
	for _, replacement := range replacements {
		result.WriteString(query[position:replacement.start])
		result.WriteString(replacement.value)
		position = replacement.end
	}
	result.WriteString(query[position:])
	return translateRemoteSQL(result.String(), dialect)
}

func translateRemoteSQL(query, dialect string) string {
	if dialect == "" || dialect == "sqlite" || dialect == "libsql" {
		return query
	}
	upper := strings.ToUpper(strings.TrimSpace(query))
	if strings.HasPrefix(upper, "CREATE TRIGGER") {
		return query
	}
	if dialect == "mysql" {
		if regexp.MustCompile(`(?i)^\s*(?:CREATE|ALTER)\s+TABLE\b`).MatchString(query) {
			query = regexp.MustCompile(`(?i)\bTIMESTAMP\b`).ReplaceAllString(query, "DATETIME")
		}
		for _, indexedColumn := range []string{"category", "actor_ip", "target_type", "target_id", "task_id", "token_prefix", "owner_id"} {
			pattern := regexp.MustCompile(`(?i)(\b` + indexedColumn + `\s+)TEXT\b`)
			query = pattern.ReplaceAllString(query, "${1}VARCHAR(191)")
		}
		query = regexp.MustCompile(`(?i)\bTEXT(\s+(?:NOT\s+NULL\s+)?PRIMARY\s+KEY)`).ReplaceAllString(query, "VARCHAR(191)$1")
		query = regexp.MustCompile(`(?i)\bTEXT(\s+(?:NOT\s+NULL\s+)?UNIQUE\b)`).ReplaceAllString(query, "VARCHAR(191)$1")
		query = regexp.MustCompile(`(?i)(\bTEXT\s+NOT\s+NULL\s+DEFAULT\s+)'((?:''|[^'])*)'`).ReplaceAllString(query, "$1('$2')")
		query = regexp.MustCompile(`(?i)INSERT\s+OR\s+IGNORE\s+INTO`).ReplaceAllString(query, "INSERT IGNORE INTO")
		query = regexp.MustCompile(`(?i)\s+ON\s+CONFLICT\s*\([^)]*\)\s+DO\s+NOTHING`).ReplaceAllString(query, "")
		query = regexp.MustCompile(`(?i)\s+ON\s+CONFLICT\s*\([^)]*\)\s+DO\s+UPDATE\s+SET\s+`).ReplaceAllString(query, " ON DUPLICATE KEY UPDATE ")
		query = regexp.MustCompile(`(?i)excluded\.([a-z_][a-z0-9_]*)`).ReplaceAllString(query, "VALUES($1)")
		query = strings.ReplaceAll(query, "strftime('%s', 'now')", "UNIX_TIMESTAMP()")
		query = strings.ReplaceAll(query, "strftime('%s','now')", "UNIX_TIMESTAMP()")
		query = strings.ReplaceAll(query, "strftime('%s', created_at)", "UNIX_TIMESTAMP(created_at)")
		query = strings.ReplaceAll(query, "strftime('%Y-%m-%d', disclosed_on)", "DATE_FORMAT(disclosed_on, '%Y-%m-%d')")
		query = regexp.MustCompile(`(?i)\bAS\s+INTEGER\b`).ReplaceAllString(query, "AS SIGNED")
		query = strings.ReplaceAll(query, "INTEGER PRIMARY KEY AUTOINCREMENT", "BIGINT NOT NULL AUTO_INCREMENT PRIMARY KEY")
		query = strings.ReplaceAll(query, "INTEGER PRIMARY KEY", "BIGINT PRIMARY KEY")
		query = strings.ReplaceAll(query, "CREATE INDEX IF NOT EXISTS", "CREATE INDEX")
		query = strings.ReplaceAll(query, "CREATE UNIQUE INDEX IF NOT EXISTS", "CREATE UNIQUE INDEX")
		if strings.Contains(query, "srv_idx_api_tokens_primary") {
			query = regexp.MustCompile(`(?i)ON\s+srv_api_tokens\s*\(owner_id\)`).ReplaceAllString(query, "ON srv_api_tokens (primary_owner_key)")
		}
		if where := strings.Index(strings.ToUpper(query), " WHERE "); strings.HasPrefix(strings.ToUpper(strings.TrimSpace(query)), "CREATE ") && where >= 0 {
			query = query[:where]
		}
		return query
	}
	if dialect == "pgx" {
		if regexp.MustCompile(`(?i)INSERT\s+OR\s+IGNORE\s+INTO`).MatchString(query) {
			query = regexp.MustCompile(`(?i)INSERT\s+OR\s+IGNORE\s+INTO`).ReplaceAllString(query, "INSERT INTO")
			query += " ON CONFLICT DO NOTHING"
		}
		query = strings.ReplaceAll(query, "BLOB", "BYTEA")
		query = strings.ReplaceAll(query, "strftime('%s', 'now')", "EXTRACT(EPOCH FROM CURRENT_TIMESTAMP)::bigint")
		query = strings.ReplaceAll(query, "strftime('%s','now')", "EXTRACT(EPOCH FROM CURRENT_TIMESTAMP)::bigint")
		query = strings.ReplaceAll(query, "strftime('%s', created_at)", "EXTRACT(EPOCH FROM created_at)::bigint")
		query = strings.ReplaceAll(query, "strftime('%Y-%m-%d', disclosed_on)", "TO_CHAR(disclosed_on, 'YYYY-MM-DD')")
		query = strings.ReplaceAll(query, "INTEGER PRIMARY KEY AUTOINCREMENT", "BIGSERIAL PRIMARY KEY")
		query = rewritePostgresAddColumn(query)
		return query
	}
	if dialect == "sqlserver" {
		for _, indexedColumn := range []string{"category", "actor_ip", "target_type", "target_id", "task_id", "token_prefix", "owner_id"} {
			pattern := regexp.MustCompile(`(?i)(\b` + indexedColumn + `\s+)TEXT\b`)
			query = pattern.ReplaceAllString(query, "${1}NVARCHAR(450)")
		}
		query = regexp.MustCompile(`(?i)\bTEXT(\s+(?:NOT\s+NULL\s+)?PRIMARY\s+KEY)`).ReplaceAllString(query, "NVARCHAR(450)$1")
		query = regexp.MustCompile(`(?i)\bTEXT(\s+(?:NOT\s+NULL\s+)?UNIQUE\b)`).ReplaceAllString(query, "NVARCHAR(450)$1")
		query = strings.ReplaceAll(query, "INTEGER PRIMARY KEY AUTOINCREMENT", "INT IDENTITY(1,1) PRIMARY KEY")
		query = strings.ReplaceAll(query, "INTEGER PRIMARY KEY", "INT PRIMARY KEY")
		query = strings.ReplaceAll(query, "BLOB", "VARBINARY(MAX)")
		query = strings.ReplaceAll(query, "BOOLEAN", "BIT")
		query = regexp.MustCompile(`(?i)\bTRUE\b`).ReplaceAllString(query, "1")
		query = regexp.MustCompile(`(?i)\bFALSE\b`).ReplaceAllString(query, "0")
		query = regexp.MustCompile(`(?i)\bTEXT\b`).ReplaceAllString(query, "NVARCHAR(MAX)")
		query = strings.ReplaceAll(query, " TIMESTAMP ", " DATETIME2 ")
		query = strings.ReplaceAll(query, "strftime('%s', 'now')", "DATEDIFF_BIG(SECOND, '1970-01-01', SYSUTCDATETIME())")
		query = strings.ReplaceAll(query, "strftime('%s','now')", "DATEDIFF_BIG(SECOND, '1970-01-01', SYSUTCDATETIME())")
		query = strings.ReplaceAll(query, "strftime('%s', created_at)", "DATEDIFF_BIG(SECOND, '1970-01-01', created_at)")
		query = rewriteSQLServerAddColumn(query)
		query = strings.ReplaceAll(query, "strftime('%Y-%m-%d', disclosed_on)", "CONVERT(varchar(10), disclosed_on, 23)")
		if rewritten, ok := rewriteSQLServerInsertIgnore(query); ok {
			return rewritten
		}
		if rewritten, ok := rewriteSQLServerUpsert(query); ok {
			return rewritten
		}
		return translateSQLServerDDL(query)
	}
	return query
}

func rewritePostgresAddColumn(query string) string {
	if strings.Contains(strings.ToUpper(query), "ADD COLUMN IF NOT EXISTS") {
		return query
	}
	pattern := regexp.MustCompile(`(?i)^(\s*ALTER\s+TABLE\s+[\w.]+\s+ADD\s+)COLUMN\s+`)
	return pattern.ReplaceAllString(query, "${1}COLUMN IF NOT EXISTS ")
}

func rewriteSQLServerAddColumn(query string) string {
	pattern := regexp.MustCompile(`(?is)^\s*ALTER\s+TABLE\s+([\w.]+)\s+ADD\s+(?:COLUMN\s+)?([\w\[\]]+)\s+(.+?)\s*;?\s*$`)
	matches := pattern.FindStringSubmatch(query)
	if matches == nil {
		return query
	}
	table := strings.TrimPrefix(matches[1], "dbo.")
	column := strings.Trim(matches[2], "[]")
	return "IF COL_LENGTH(N'dbo." + table + "', N'" + column + "') IS NULL ALTER TABLE dbo." + table + " ADD " + column + " " + matches[3]
}

func rewriteSQLServerUpsert(query string) (string, bool) {
	pattern := regexp.MustCompile(`(?is)^\s*INSERT\s+INTO\s+([\w.\[\]]+)\s*\(([^)]*)\)\s*VALUES\s*\(([^)]*)\)\s+ON\s+CONFLICT\s*\(([^)]*)\)\s+DO\s+(NOTHING|UPDATE\s+SET\s+(.+))\s*;?\s*$`)
	matches := pattern.FindStringSubmatch(query)
	if matches == nil {
		return "", false
	}
	table, columnsText, valuesText, keyText := matches[1], matches[2], matches[3], matches[4]
	columns, values, keys := splitSQLList(columnsText), splitSQLList(valuesText), splitSQLList(keyText)
	if len(columns) != len(values) || len(keys) == 0 {
		return "", false
	}
	conditions := make([]string, 0, len(keys))
	for _, key := range keys {
		found := false
		for index, column := range columns {
			if strings.EqualFold(strings.TrimSpace(column), strings.TrimSpace(key)) {
				conditions = append(conditions, table+"."+strings.TrimSpace(key)+" = "+strings.TrimSpace(values[index]))
				found = true
				break
			}
		}
		if !found {
			return "", false
		}
	}
	condition := strings.Join(conditions, " AND ")
	if strings.EqualFold(matches[5], "NOTHING") {
		return "IF NOT EXISTS (SELECT 1 FROM " + table + " WHERE " + condition + ") INSERT INTO " + table + " (" + columnsText + ") VALUES (" + valuesText + ")", true
	}
	assignments := regexp.MustCompile(`(?i)excluded\.([a-z_][a-z0-9_]*)`).ReplaceAllString(matches[6], "source.$1")
	sourceColumns := make([]string, 0, len(columns))
	for _, column := range columns {
		sourceColumns = append(sourceColumns, "source."+strings.TrimSpace(column))
	}
	return "MERGE " + table + " AS target USING (VALUES (" + valuesText + ")) AS source (" + columnsText + ") ON " + strings.ReplaceAll(condition, table+".", "target.") + " WHEN MATCHED THEN UPDATE SET " + assignments + " WHEN NOT MATCHED THEN INSERT (" + columnsText + ") VALUES (" + strings.Join(sourceColumns, ", ") + ");", true
}

func rewriteSQLServerInsertIgnore(query string) (string, bool) {
	pattern := regexp.MustCompile(`(?is)^\s*INSERT\s+OR\s+IGNORE\s+INTO\s+([\w.\[\]]+)\s*\(([^)]*)\)\s*VALUES\s*\(([^)]*)\)\s*;?\s*$`)
	matches := pattern.FindStringSubmatch(query)
	if matches == nil {
		return "", false
	}
	columns, values := splitSQLList(matches[2]), splitSQLList(matches[3])
	if len(columns) == 0 || len(columns) != len(values) {
		return "", false
	}
	return "IF NOT EXISTS (SELECT 1 FROM " + matches[1] + " WHERE " + strings.TrimSpace(columns[0]) + " = " + strings.TrimSpace(values[0]) + ") INSERT INTO " + matches[1] + " (" + matches[2] + ") VALUES (" + matches[3] + ")", true
}

func splitSQLList(value string) []string {
	var result []string
	start, depth := 0, 0
	quote := byte(0)
	for index := 0; index < len(value); index++ {
		current := value[index]
		if quote != 0 {
			if current == quote {
				if index+1 < len(value) && value[index+1] == quote {
					index++
				} else {
					quote = 0
				}
			}
			continue
		}
		switch current {
		case '\'', '"', '`':
			quote = current
		case '(':
			depth++
		case ')':
			depth--
		case ',':
			if depth == 0 {
				result = append(result, strings.TrimSpace(value[start:index]))
				start = index + 1
			}
		}
	}
	result = append(result, strings.TrimSpace(value[start:]))
	return result
}

func translateSQLServerDDL(query string) string {
	trimmed := strings.TrimSpace(query)
	upper := strings.ToUpper(trimmed)
	if strings.HasPrefix(upper, "ALTER TABLE ") {
		return rewriteSQLServerAddColumn(trimmed)
	}
	if strings.HasPrefix(upper, "CREATE TABLE IF NOT EXISTS ") {
		name := strings.Fields(trimmed)[5]
		name = strings.TrimPrefix(strings.Trim(name, "`\"[]"), "dbo.")
		return "IF OBJECT_ID(N'dbo." + name + "', N'U') IS NULL CREATE TABLE dbo." + name + strings.TrimPrefix(trimmed[len("CREATE TABLE IF NOT EXISTS "):], strings.Fields(trimmed)[5])
	}
	if strings.HasPrefix(upper, "CREATE INDEX IF NOT EXISTS ") || strings.HasPrefix(upper, "CREATE UNIQUE INDEX IF NOT EXISTS ") {
		unique := strings.HasPrefix(upper, "CREATE UNIQUE INDEX IF NOT EXISTS ")
		prefix := "CREATE INDEX IF NOT EXISTS "
		if unique {
			prefix = "CREATE UNIQUE INDEX IF NOT EXISTS "
		}
		remaining := strings.TrimPrefix(trimmed, prefix)
		fields := strings.Fields(remaining)
		if len(fields) < 3 || !strings.EqualFold(fields[1], "ON") {
			return query
		}
		index, rawTable := strings.Trim(fields[0], "`\"[]"), strings.Trim(fields[2], "`\"[]")
		table, columns, _ := strings.Cut(rawTable, "(")
		table = strings.TrimPrefix(table, "dbo.")
		tableReference := "dbo." + table
		if columns != "" {
			tableReference += "(" + columns
		}
		kind := "INDEX"
		if unique {
			kind = "UNIQUE INDEX"
		}
		statement := strings.TrimPrefix(remaining, fields[0])
		return "IF NOT EXISTS (SELECT 1 FROM sys.indexes WHERE name = N'" + index + "' AND object_id = OBJECT_ID(N'dbo." + table + "')) CREATE " + kind + " " + index + strings.Replace(statement, " ON "+fields[2], " ON "+tableReference, 1)
	}
	return query
}

func rewriteTableInfoQuery(query, dialect string) (string, bool) {
	trimmed := strings.TrimSpace(query)
	lower := strings.ToLower(trimmed)
	if !strings.HasPrefix(lower, "pragma table_info(") || !strings.HasSuffix(trimmed, ")") {
		return "", false
	}
	name := strings.TrimSpace(trimmed[len("pragma table_info(") : len(trimmed)-1])
	name = strings.Trim(name, "\"'`[]")
	name = strings.ReplaceAll(name, "''", "'")
	if _, ok := serverDatabaseIdentifiers[strings.ToLower(name)]; !ok {
		return "", false
	}
	table := DatabaseIdentifier(dialect, name)
	switch dialect {
	case "pgx":
		return "SELECT ordinal_position - 1, column_name, data_type, CASE WHEN is_nullable = 'NO' THEN 1 ELSE 0 END, column_default, CASE WHEN EXISTS (SELECT 1 FROM information_schema.table_constraints tc JOIN information_schema.key_column_usage ku ON tc.constraint_name = ku.constraint_name AND tc.table_schema = ku.table_schema WHERE tc.constraint_type = 'PRIMARY KEY' AND ku.table_schema = c.table_schema AND ku.table_name = c.table_name AND ku.column_name = c.column_name) THEN 1 ELSE 0 END FROM information_schema.columns c WHERE table_schema = current_schema() AND table_name = '" + table + "' ORDER BY ordinal_position", true
	case "mysql":
		return "SELECT ordinal_position - 1, column_name, column_type, CASE WHEN is_nullable = 'NO' THEN 1 ELSE 0 END, column_default, CASE WHEN column_key = 'PRI' THEN 1 ELSE 0 END FROM information_schema.columns WHERE table_schema = DATABASE() AND table_name = '" + table + "' ORDER BY ordinal_position", true
	case "sqlserver":
		return "SELECT c.column_id - 1, c.name, TYPE_NAME(c.user_type_id), CASE WHEN c.is_nullable = 0 THEN 1 ELSE 0 END, dc.definition, CASE WHEN EXISTS (SELECT 1 FROM sys.indexes i JOIN sys.index_columns ic ON i.object_id = ic.object_id AND i.index_id = ic.index_id WHERE i.is_primary_key = 1 AND ic.object_id = c.object_id AND ic.column_id = c.column_id) THEN 1 ELSE 0 END FROM sys.columns c LEFT JOIN sys.default_constraints dc ON dc.object_id = c.default_object_id WHERE c.object_id = OBJECT_ID(N'dbo." + table + "') ORDER BY c.column_id", true
	default:
		return "", false
	}
}

type sqlReplacement struct {
	start int
	end   int
	value string
}

func tokenizeSQL(query string) []sqlToken {
	tokens := make([]sqlToken, 0, len(query)/5)
	for index := 0; index < len(query); {
		start := index
		current := query[index]
		if isSQLSpace(current) {
			index++
			continue
		}
		if current == '-' && index+1 < len(query) && query[index+1] == '-' {
			index += 2
			for index < len(query) && query[index] != '\n' {
				index++
			}
			continue
		}
		if current == '/' && index+1 < len(query) && query[index+1] == '*' {
			index += 2
			for index+1 < len(query) && (query[index] != '*' || query[index+1] != '/') {
				index++
			}
			if index+1 < len(query) {
				index += 2
			}
			continue
		}
		if current == '\'' {
			index++
			for index < len(query) {
				if query[index] == '\'' {
					index++
					if index < len(query) && query[index] == '\'' {
						index++
						continue
					}
					break
				}
				index++
			}
			tokens = append(tokens, sqlToken{start, index, 's'})
			continue
		}
		if current == '"' || current == '`' || current == '[' {
			closing := current
			if current == '[' {
				closing = ']'
			}
			index++
			for index < len(query) {
				if query[index] == closing {
					index++
					break
				}
				index++
			}
			tokens = append(tokens, sqlToken{start, index, 'q'})
			continue
		}
		if isSQLIdentifierStart(current) {
			index++
			for index < len(query) && isSQLIdentifierPart(query[index]) {
				index++
			}
			tokens = append(tokens, sqlToken{start, index, 'w'})
			continue
		}
		index++
		tokens = append(tokens, sqlToken{start, index, current})
	}
	return tokens
}

func isSQLIdentifierStart(value byte) bool {
	return value == '_' || value >= 'a' && value <= 'z' || value >= 'A' && value <= 'Z'
}

func isSQLIdentifierPart(value byte) bool {
	return isSQLIdentifierStart(value) || value >= '0' && value <= '9'
}

func isSQLSpace(value byte) bool {
	return value == ' ' || value == '\t' || value == '\n' || value == '\r' || value == '\f'
}

func isSQLKeyword(value string) bool {
	switch value {
	case "if", "not", "exists", "or", "ignore", "replace", "abort", "fail", "rollback", "only", "select":
		return true
	default:
		return false
	}
}

func unquoteSQLIdentifier(value string) string {
	if len(value) < 2 {
		return value
	}
	if value[0] == '[' && value[len(value)-1] == ']' {
		return value[1 : len(value)-1]
	}
	if value[0] == value[len(value)-1] && (value[0] == '`' || value[0] == '"') {
		return strings.ReplaceAll(value[1:len(value)-1], string(value[0])+string(value[0]), string(value[0]))
	}
	return value
}

func quoteSQLIdentifier(original, mapped string) string {
	if len(original) < 2 {
		return mapped
	}
	opening, closing := original[0], original[len(original)-1]
	if opening == '[' && closing == ']' {
		return "[" + strings.ReplaceAll(mapped, "]", "]]") + "]"
	}
	if opening == closing && (opening == '`' || opening == '"') {
		quote := string(opening)
		return quote + strings.ReplaceAll(mapped, quote, quote+quote) + quote
	}
	return mapped
}
