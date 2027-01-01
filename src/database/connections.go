package database

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"crypto/x509"
	"database/sql"
	"database/sql/driver"
	"encoding/hex"
	"errors"
	"fmt"
	"log"
	"net"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	mysqldriver "github.com/go-sql-driver/mysql"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/stdlib"
	mssql "github.com/microsoft/go-mssqldb"
	"github.com/microsoft/go-mssqldb/msdsn"
	"github.com/redis/go-redis/v9"
	"github.com/tursodatabase/libsql-client-go/libsql"
)

type PoolOptions struct {
	MaxOpen     int
	MaxIdle     int
	MaxLifetime time.Duration
	MaxIdleTime time.Duration
}

type DatabaseOptions struct {
	Driver              string
	URL                 string
	Host                string
	Port                int
	Name                string
	Username            string
	Password            string
	SSLMode             string
	SSLCa               string
	SSLCert             string
	SSLKey              string
	Token               string
	DataDir             string
	Pool                PoolOptions
	Cache               ReplicaOptions
	SkipSchema          bool
	AllowOfflineStartup bool
}

// OpenConfigured opens the database selected by the saved server configuration.
// It never falls back to a different database.
func OpenConfigured(options DatabaseOptions) (*sql.DB, error) {
	driverName := normalizeDatabaseDriver(options.Driver)
	if scheme := connectionScheme(options.URL); scheme != "" {
		switch scheme {
		case "libsql", "https", "http":
			driverName = "libsql"
		case "file":
			driverName = "sqlite"
		case "postgres", "postgresql", "pgsql":
			driverName = "pgx"
		case "mysql", "mariadb":
			driverName = "mysql"
		case "sqlserver", "mssql":
			driverName = "sqlserver"
		}
	}
	if driverName == "" {
		driverName = "sqlite"
	}
	if driverName == "sqlserver" {
		options = sqlServerTLSOptions(options)
	}
	if driverName == "sqlite" {
		databasePath, err := sqlitePath(options.URL, options.DataDir)
		if err != nil {
			return nil, err
		}
		pool := normalizePoolOptions(options.Pool)
		if options.SkipSchema {
			return OpenSQLiteDatabaseWithoutSchemaWithPool(databasePath, pool)
		}
		return OpenSQLiteDatabaseWithPool(databasePath, pool)
	}
	if driverName != "libsql" {
		if driverName != "pgx" && driverName != "mysql" && driverName != "sqlserver" {
			return nil, errors.New("server.database.driver: unsupported database driver")
		}
		dsn, err := remoteDatabaseDSN(driverName, options)
		if err != nil {
			return nil, err
		}
		connector, err := remoteDatabaseConnectorWithOptions(driverName, dsn, options)
		if err != nil {
			return nil, errors.New("server.database.url: invalid connection string")
		}
		var replica *ReadReplica
		if !options.SkipSchema {
			if options.DataDir == "" {
				return nil, errors.New("server.data.dir is required for the remote database mirror")
			}
			options.Cache.OfflineMode = true
			cachePath := strings.ReplaceAll(options.Cache.Path, "{data_dir}", options.DataDir)
			if strings.TrimSpace(cachePath) == "" {
				cachePath = filepath.Join(options.DataDir, "db", "cache.db")
			}
			if !filepath.IsAbs(cachePath) {
				cachePath = filepath.Join(options.DataDir, cachePath)
			}
			replica, err = OpenReadReplica(cachePath, options.Cache)
			if err != nil {
				return nil, fmt.Errorf("open SQLite database cache: %w", err)
			}
		}
		if replica != nil {
			remoteDB := sql.OpenDB(instrumentedConnector{base: connector, rewrite: true, dialect: driverName})
			configureDatabasePool(remoteDB, options.Pool)
			databaseDialects.Store(remoteDB, driverName)
			replica.SetOwnedRemote(remoteDB)
		}
		db := sql.OpenDB(instrumentedConnector{base: connector, rewrite: true, replica: replica, dialect: driverName})
		configureDatabasePool(db, options.Pool)
		databaseDialects.Store(db, driverName)
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = db.PingContext(ctx)
		cancel()
		if err != nil {
			if replica != nil && options.AllowOfflineStartup && replica.HasFreshCache() {
				replica.SetReady()
				replica.mu.Lock()
				replica.openedOffline = true
				replica.mu.Unlock()
				replica.setDegradedWithError(err)
				replicaRegistry.Store(db, replica)
				replica.Start()
				return db, nil
			}
			_ = Close(db)
			if replica != nil {
				_ = replica.Close()
			}
			return nil, errors.New("database connection failed")
		}
		if !options.SkipSchema {
			if err := EnsureSchema(context.Background(), db); err != nil {
				log.Printf("ERROR: database schema initialization failed; starting in maintenance mode: %v", err)
			}
		}
		if replica != nil {
			replica.SetReady()
			if err := replica.syncOrRecover(context.Background()); err != nil {
				replica.warn(err)
			}
			replicaRegistry.Store(db, replica)
			replica.Start()
		}
		return db, nil
	}
	remoteURL := strings.TrimSpace(options.URL)
	if remoteURL == "" && strings.TrimSpace(options.Host) != "" {
		remoteURL = "libsql://" + strings.TrimSpace(options.Host)
	}
	connector, err := libSQLConnector(remoteURL, options.Token)
	if err != nil {
		return nil, err
	}
	var replica *ReadReplica
	if !options.SkipSchema {
		if options.DataDir == "" {
			return nil, errors.New("server.data.dir is required for the remote database mirror")
		}
		options.Cache.OfflineMode = true
		cachePath := strings.ReplaceAll(options.Cache.Path, "{data_dir}", options.DataDir)
		if strings.TrimSpace(cachePath) == "" {
			cachePath = filepath.Join(options.DataDir, "db", "cache.db")
		}
		if !filepath.IsAbs(cachePath) {
			cachePath = filepath.Join(options.DataDir, cachePath)
		}
		var replicaErr error
		replica, replicaErr = OpenReadReplica(cachePath, options.Cache)
		if replicaErr != nil {
			return nil, fmt.Errorf("open SQLite database cache: %w", replicaErr)
		}
	}
	if replica != nil {
		remoteDB := sql.OpenDB(instrumentedConnector{base: connector, rewrite: true, dialect: "libsql"})
		pool := normalizePoolOptions(options.Pool)
		remoteDB.SetMaxOpenConns(pool.MaxOpen)
		remoteDB.SetMaxIdleConns(pool.MaxIdle)
		remoteDB.SetConnMaxLifetime(pool.MaxLifetime)
		remoteDB.SetConnMaxIdleTime(pool.MaxIdleTime)
		databaseDialects.Store(remoteDB, "libsql")
		replica.SetOwnedRemote(remoteDB)
	}
	db := sql.OpenDB(instrumentedConnector{base: connector, rewrite: true, replica: replica, dialect: "libsql"})
	databaseDialects.Store(db, "libsql")
	pool := normalizePoolOptions(options.Pool)
	db.SetMaxOpenConns(pool.MaxOpen)
	db.SetMaxIdleConns(pool.MaxIdle)
	db.SetConnMaxLifetime(pool.MaxLifetime)
	db.SetConnMaxIdleTime(pool.MaxIdleTime)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	err = db.PingContext(ctx)
	cancel()
	if err != nil {
		if replica != nil && options.AllowOfflineStartup && replica.HasFreshCache() {
			replica.SetReady()
			replica.mu.Lock()
			replica.openedOffline = true
			replica.mu.Unlock()
			replica.setDegradedWithError(err)
			replicaRegistry.Store(db, replica)
			replica.Start()
			return db, nil
		}
		_ = db.Close()
		databaseDialects.Delete(db)
		if replica != nil {
			_ = replica.Close()
		}
		return nil, fmt.Errorf("database connection failed: %w", err)
	}
	if !options.SkipSchema {
		if err := EnsureSchema(context.Background(), db); err != nil {
			log.Printf("ERROR: database schema initialization failed; starting in maintenance mode: %v", err)
		}
	}
	if replica != nil {
		replica.SetReady()
		if err := replica.syncOrRecover(context.Background()); err != nil {
			// The remote database remains authoritative; a cache sync failure only
			// marks the replica unavailable and does not prevent online startup.
			replica.warn(err)
		}
		replicaRegistry.Store(db, replica)
		replica.Start()
	}
	return db, nil
}

func remoteDatabaseConnector(driverName, dsn string) (driver.Connector, error) {
	return remoteDatabaseConnectorWithOptions(driverName, dsn, DatabaseOptions{})
}

func remoteDatabaseConnectorWithOptions(driverName, dsn string, options DatabaseOptions) (driver.Connector, error) {
	switch driverName {
	case "pgx":
		config, err := pgx.ParseConfig(dsn)
		if err != nil {
			return nil, err
		}
		return stdlib.GetConnector(*config), nil
	case "mysql":
		config, err := mysqldriver.ParseDSN(dsn)
		if err != nil {
			return nil, err
		}
		return mysqldriver.NewConnector(config)
	case "sqlserver":
		if options.URL == "" && strings.Contains(dsn, "://") {
			options.URL = dsn
		}
		options = sqlServerTLSOptions(options)
		config, err := msdsn.Parse(dsn)
		if err != nil {
			return nil, err
		}
		if config.Encryption == msdsn.EncryptionStrict {
			return nil, errors.New("server.database.url: unsupported SQL Server TLS mode")
		}
		mode := strings.ToLower(options.SSLMode)
		hasEncrypt := hasSQLServerParameter(config.Parameters, "encrypt")
		if !hasEncrypt {
			if mode == "" && options.SSLCa != "" {
				mode = "verify-full"
			} else if mode == "" && (options.SSLCert != "" || options.SSLKey != "") {
				mode = "require"
			}
			switch mode {
			case "", "disable", "prefer":
				config.Encryption = msdsn.EncryptionDisabled
			case "require":
				config.Encryption = msdsn.EncryptionRequired
				config.TrustServerCertificate = true
			case "verify-ca", "verify-full":
				config.Encryption = msdsn.EncryptionRequired
				config.TrustServerCertificate = false
			default:
				return nil, errors.New("server.database.sslmode: unsupported SQL Server TLS mode")
			}
			if config.Encryption != msdsn.EncryptionDisabled {
				config.TLSConfig, err = msdsn.SetupTLS("", "", config.TrustServerCertificate, config.Host, "")
				if err != nil {
					return nil, errors.New("server.database: could not configure SQL Server TLS")
				}
			}
		} else if !strings.Contains(dsn, "://") {
			mode = ""
			if config.Encryption != msdsn.EncryptionDisabled && !hasSQLServerParameter(config.Parameters, "trustservercertificate") && options.SSLCa == "" {
				config.TrustServerCertificate = true
				config.TLSConfig, err = msdsn.SetupTLS("", "", true, config.Host, "")
				if err != nil {
					return nil, errors.New("server.database: could not configure SQL Server TLS")
				}
			}
		}
		if options.SSLCa != "" && config.TLSConfig != nil && !config.TrustServerCertificate && config.TLSConfig.RootCAs == nil {
			config.TLSConfig, err = msdsn.SetupTLS(options.SSLCa, "", false, config.TLSConfig.ServerName, "")
			if err != nil {
				return nil, errors.New("server.database.ssl_ca: could not load CA certificate")
			}
		}
		if options.SSLCert != "" {
			certificate, err := tls.LoadX509KeyPair(options.SSLCert, options.SSLKey)
			if err != nil {
				return nil, errors.New("server.database.ssl_cert and server.database.ssl_key: could not load client certificate")
			}
			if config.TLSConfig == nil {
				return nil, errors.New("server.database: SQL Server TLS is not enabled")
			}
			config.TLSConfig.Certificates = []tls.Certificate{certificate}
		}
		if config.TLSConfig == nil && (options.SSLCa != "" || options.SSLCert != "" || options.SSLKey != "") {
			return nil, errors.New("server.database.sslmode=disable cannot be combined with TLS files")
		}
		if strings.EqualFold(mode, "verify-ca") && config.TLSConfig != nil && config.Encryption != msdsn.EncryptionDisabled && !config.TrustServerCertificate {
			config.TLSConfig.InsecureSkipVerify = true
			config.TLSConfig.VerifyConnection = func(state tls.ConnectionState) error {
				if len(state.PeerCertificates) == 0 {
					return errors.New("database server did not present a TLS certificate")
				}
				intermediates := x509.NewCertPool()
				for _, certificate := range state.PeerCertificates[1:] {
					intermediates.AddCert(certificate)
				}
				_, err := state.PeerCertificates[0].Verify(x509.VerifyOptions{
					Roots:         config.TLSConfig.RootCAs,
					Intermediates: intermediates,
					KeyUsages:     []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
				})
				return err
			}
		}
		return mssql.NewConnectorConfig(config), nil
	default:
		return nil, errors.New("unsupported remote database driver")
	}
}

func hasSQLServerParameter(parameters map[string]string, name string) bool {
	canonicalName := strings.NewReplacer(" ", "", "_", "").Replace(strings.ToLower(name))
	for key := range parameters {
		if strings.NewReplacer(" ", "", "_", "").Replace(strings.ToLower(key)) == canonicalName {
			return true
		}
	}
	return false
}

func sqlServerTLSOptions(options DatabaseOptions) DatabaseOptions {
	parsed, err := url.Parse(strings.TrimSpace(options.URL))
	if err != nil || parsed == nil {
		return options
	}
	query := parsed.Query()
	if mode := query.Get("sslmode"); mode != "" {
		options.SSLMode = mode
	} else if query.Get("encrypt") != "" {
		options.SSLMode = ""
	}
	if value := firstQueryValue(query, "ssl_ca", "sslrootcert", "certificate"); value != "" {
		options.SSLCa = value
	}
	if value := firstQueryValue(query, "ssl_cert", "sslcert"); value != "" {
		options.SSLCert = value
	}
	if value := firstQueryValue(query, "ssl_key", "sslkey"); value != "" {
		options.SSLKey = value
	}
	return options
}

func firstQueryValue(query url.Values, names ...string) string {
	for _, name := range names {
		if value := query.Get(name); value != "" {
			return value
		}
	}
	return ""
}

func configureDatabasePool(db *sql.DB, value PoolOptions) {
	pool := normalizePoolOptions(value)
	db.SetMaxOpenConns(pool.MaxOpen)
	db.SetMaxIdleConns(pool.MaxIdle)
	db.SetConnMaxLifetime(pool.MaxLifetime)
	db.SetConnMaxIdleTime(pool.MaxIdleTime)
}

func remoteDatabaseDSN(driverName string, options DatabaseOptions) (string, error) {
	if driverName == "sqlserver" {
		options = sqlServerTLSOptions(options)
	}
	value := strings.TrimSpace(options.URL)
	if value == "" {
		if options.Host == "" || options.Name == "" {
			return "", errors.New("server.database: URL or host and name are required")
		}
		scheme := map[string]string{"pgx": "postgres", "mysql": "mysql", "sqlserver": "sqlserver"}[driverName]
		port := options.Port
		if port == 0 {
			port = map[string]int{"pgx": 5432, "mysql": 3306, "sqlserver": 1433}[driverName]
		}
		databasePath := "/" + url.PathEscape(options.Name)
		if driverName == "sqlserver" {
			databasePath = "/?database=" + url.QueryEscape(options.Name)
		}
		value = scheme + "://" + net.JoinHostPort(options.Host, strconv.Itoa(port)) + databasePath
		if options.Username != "" || options.Password != "" {
			value = scheme + "://" + url.UserPassword(options.Username, options.Password).String() + "@" + net.JoinHostPort(options.Host, strconv.Itoa(port)) + databasePath
		}
	}
	if strings.Contains(value, "://") {
		parsed, err := url.Parse(value)
		if err != nil || parsed.Hostname() == "" || parsed.Fragment != "" {
			return "", errors.New("server.database.url: invalid connection string; use the driver's URL form")
		}
		query := parsed.Query()
		if driverName == "mysql" {
			if strings.TrimSpace(options.URL) != "" {
				options.Username = ""
				options.Password = ""
				options.Name = ""
				options.Port = 0
			}
			return mysqlDatabaseDSN(parsed, options)
		}
		if options.SSLMode != "" && query.Get("sslmode") == "" {
			query.Set("sslmode", options.SSLMode)
		}
		if driverName != "sqlserver" && options.SSLCa != "" && query.Get("sslrootcert") == "" {
			query.Set("sslrootcert", options.SSLCa)
		}
		if driverName != "sqlserver" && options.SSLCert != "" && query.Get("sslcert") == "" {
			query.Set("sslcert", options.SSLCert)
		}
		if driverName != "sqlserver" && options.SSLKey != "" && query.Get("sslkey") == "" {
			query.Set("sslkey", options.SSLKey)
		}
		if driverName == "pgx" {
			mode := options.SSLMode
			if queryMode := query.Get("sslmode"); queryMode != "" {
				mode = queryMode
			}
			sslCA := query.Get("sslrootcert")
			sslCert := query.Get("sslcert")
			sslKey := query.Get("sslkey")
			if sslCert == "" != (sslKey == "") {
				return "", errors.New("server.database.ssl_cert and server.database.ssl_key must be configured together")
			}
			if strings.EqualFold(mode, "disable") && (sslCA != "" || sslCert != "" || sslKey != "") {
				return "", errors.New("server.database.sslmode=disable cannot be combined with TLS files")
			}
			if query.Get("sslmode") == "" {
				if options.SSLMode != "" {
					query.Set("sslmode", options.SSLMode)
				} else if options.SSLCa != "" {
					query.Set("sslmode", "verify-full")
				} else if options.SSLCert != "" || options.SSLKey != "" {
					query.Set("sslmode", "require")
				} else {
					query.Set("sslmode", "disable")
				}
			}
		}
		if options.SSLCert != "" && options.SSLKey == "" || options.SSLKey != "" && options.SSLCert == "" {
			return "", errors.New("server.database.ssl_cert and server.database.ssl_key must be configured together")
		}
		if driverName == "sqlserver" {
			mode := strings.ToLower(options.SSLMode)
			if queryMode := query.Get("sslmode"); queryMode != "" {
				mode = strings.ToLower(queryMode)
			}
			query.Del("sslmode")
			if query.Get("certificate") == "" && options.SSLCa != "" {
				query.Set("certificate", options.SSLCa)
			}
			for _, name := range []string{"ssl_ca", "sslrootcert", "ssl_cert", "sslcert", "ssl_key", "sslkey"} {
				query.Del(name)
			}
			if mode == "" && options.SSLCa != "" {
				mode = "verify-full"
			} else if mode == "" && (options.SSLCert != "" || options.SSLKey != "") {
				mode = "require"
			}
			if query.Get("encrypt") == "" {
				switch mode {
				case "", "disable":
					query.Set("encrypt", "disable")
				case "require":
					query.Set("encrypt", "true")
					query.Set("TrustServerCertificate", "true")
				case "verify-ca":
					query.Set("encrypt", "true")
					query.Set("TrustServerCertificate", "false")
				case "verify-full":
					query.Set("encrypt", "true")
					query.Set("TrustServerCertificate", "false")
				case "prefer":
					query.Set("encrypt", "disable")
				default:
					return "", errors.New("server.database.sslmode: unsupported SQL Server TLS mode")
				}
			}
			if strings.EqualFold(query.Get("encrypt"), "disable") && (options.SSLCa != "" || options.SSLCert != "" || options.SSLKey != "") {
				return "", errors.New("server.database.encrypt=disable cannot be combined with TLS files")
			}
			if query.Get("TrustServerCertificate") == "" && query.Get("trustservercertificate") == "" && query.Get("encrypt") != "disable" {
				trustServerCertificate := "true"
				if mode == "verify-ca" || mode == "verify-full" || options.SSLCa != "" {
					trustServerCertificate = "false"
				}
				query.Set("TrustServerCertificate", trustServerCertificate)
			}
		}
		parsed.RawQuery = query.Encode()
		return parsed.String(), nil
	}
	if driverName == "sqlserver" || driverName == "pgx" {
		return value, nil
	}
	if driverName == "mysql" {
		if _, err := mysqldriver.ParseDSN(value); err != nil {
			return "", errors.New("server.database.url: invalid native MySQL connection string")
		}
		return value, nil
	}
	return "", errors.New("server.database.url: invalid connection string; use a URL or host and database name")
}

func mysqlDatabaseDSN(parsed *url.URL, options DatabaseOptions) (string, error) {
	if parsed.Scheme != "mysql" && parsed.Scheme != "mariadb" || parsed.Hostname() == "" {
		return "", errors.New("server.database.url: invalid MySQL URL")
	}
	username, password := options.Username, options.Password
	if parsed.User != nil {
		username = parsed.User.Username()
		password, _ = parsed.User.Password()
	}
	databaseName := strings.TrimPrefix(parsed.Path, "/")
	if databaseName == "" {
		databaseName = options.Name
	}
	if databaseName == "" {
		return "", errors.New("server.database: MySQL database name is required")
	}
	port := parsed.Port()
	if port == "" && options.Port > 0 {
		port = strconv.Itoa(options.Port)
	}
	if port == "" {
		port = "3306"
	}
	query := parsed.Query()
	mode := strings.ToLower(options.SSLMode)
	if queryMode := query.Get("tls"); queryMode != "" {
		mode = strings.ToLower(queryMode)
	} else if queryMode := query.Get("sslmode"); queryMode != "" {
		mode = strings.ToLower(queryMode)
	} else if queryMode := query.Get("ssl"); queryMode != "" {
		mode = strings.ToLower(queryMode)
	}
	if query.Get("ssl_ca") != "" {
		options.SSLCa = query.Get("ssl_ca")
	} else if query.Get("sslrootcert") != "" {
		options.SSLCa = query.Get("sslrootcert")
	}
	if query.Get("ssl_cert") != "" {
		options.SSLCert = query.Get("ssl_cert")
	} else if query.Get("sslcert") != "" {
		options.SSLCert = query.Get("sslcert")
	}
	if query.Get("ssl_key") != "" {
		options.SSLKey = query.Get("ssl_key")
	} else if query.Get("sslkey") != "" {
		options.SSLKey = query.Get("sslkey")
	}
	query.Del("sslmode")
	query.Del("ssl")
	query.Del("ssl_ca")
	query.Del("sslrootcert")
	query.Del("ssl_cert")
	query.Del("sslcert")
	query.Del("ssl_key")
	query.Del("sslkey")
	if mode == "" && (options.SSLCa != "" || options.SSLCert != "" || options.SSLKey != "") {
		mode = "verify-full"
	}
	if options.SSLCert != "" && options.SSLKey == "" || options.SSLKey != "" && options.SSLCert == "" {
		return "", errors.New("server.database.ssl_cert and server.database.ssl_key must be configured together")
	}
	if options.SSLCert != "" || options.SSLCa != "" {
		if mode == "disable" {
			return "", errors.New("server.database.sslmode=disable cannot be combined with TLS files")
		}
		tlsConfig := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: parsed.Hostname()}
		if mode == "require" || mode == "true" || mode == "required" || mode == "verify-ca" {
			tlsConfig.InsecureSkipVerify = true
		}
		if mode == "verify-ca" {
			pool, err := x509.SystemCertPool()
			if err != nil || pool == nil {
				pool = x509.NewCertPool()
			}
			tlsConfig.RootCAs = pool
			tlsConfig.VerifyConnection = func(state tls.ConnectionState) error {
				return verifyMySQLCertificateChain(state, tlsConfig.RootCAs)
			}
		}
		if options.SSLCa != "" {
			pem, err := os.ReadFile(options.SSLCa)
			if err != nil {
				return "", errors.New("server.database.ssl_ca: could not read CA certificate")
			}
			pool, err := x509.SystemCertPool()
			if err != nil || pool == nil {
				pool = x509.NewCertPool()
			}
			if !pool.AppendCertsFromPEM(pem) {
				return "", errors.New("server.database.ssl_ca: invalid CA certificate")
			}
			tlsConfig.RootCAs = pool
		}
		if options.SSLCert != "" {
			certificate, err := tls.LoadX509KeyPair(options.SSLCert, options.SSLKey)
			if err != nil {
				return "", errors.New("server.database.ssl_cert and server.database.ssl_key: could not load client certificate")
			}
			tlsConfig.Certificates = []tls.Certificate{certificate}
		}
		profileDigest := sha256.Sum256([]byte(parsed.Host + options.SSLCa + options.SSLCert + options.SSLKey + mode))
		profile := "countries-" + hex.EncodeToString(profileDigest[:8])
		if err := mysqldriver.RegisterTLSConfig(profile, tlsConfig); err != nil {
			return "", errors.New("server.database: could not register MySQL TLS profile")
		}
		query.Set("tls", profile)
	}
	if mode == "disable" && (options.SSLCa != "" || options.SSLCert != "" || options.SSLKey != "") {
		return "", errors.New("server.database.sslmode=disable cannot be combined with TLS files")
	}
	switch mode {
	case "", "disable":
		query.Set("tls", "false")
	case "prefer", "optional", "preferred":
		query.Set("tls", "preferred")
	case "require", "true", "required":
		query.Set("tls", "skip-verify")
	case "verify-ca", "verify-full":
		query.Set("tls", "true")
	default:
		return "", errors.New("server.database.sslmode: unsupported MySQL TLS mode")
	}
	address := net.JoinHostPort(parsed.Hostname(), port)
	credentials := url.UserPassword(username, password)
	return credentials.String() + "@tcp(" + address + ")/" + databaseName + "?" + query.Encode(), nil
}

func verifyMySQLCertificateChain(state tls.ConnectionState, roots *x509.CertPool) error {
	if len(state.PeerCertificates) == 0 {
		return errors.New("database server did not present a TLS certificate")
	}
	intermediates := x509.NewCertPool()
	for _, certificate := range state.PeerCertificates[1:] {
		intermediates.AddCert(certificate)
	}
	_, err := state.PeerCertificates[0].Verify(x509.VerifyOptions{
		Roots: roots, Intermediates: intermediates,
		KeyUsages: []x509.ExtKeyUsage{x509.ExtKeyUsageServerAuth},
	})
	return err
}

// OpenedOffline reports whether OpenConfigured returned this remote handle
// using a previously synchronized local read cache.
func OpenedOffline(db *sql.DB) bool {
	value, ok := replicaRegistry.Load(db)
	if !ok {
		return false
	}
	replica := value.(*ReadReplica)
	replica.mu.RLock()
	defer replica.mu.RUnlock()
	return replica.openedOffline
}

func normalizeDatabaseDriver(value string) string {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "", "sqlite", "sqlite2", "sqlite3":
		return "sqlite"
	case "libsql", "turso":
		return "libsql"
	case "postgres", "pgsql", "postgresql", "pgx":
		return "pgx"
	case "mariadb", "mysql":
		return "mysql"
	case "mssql", "sqlserver":
		return "sqlserver"
	default:
		return strings.ToLower(strings.TrimSpace(value))
	}
}

func normalizePoolOptions(pool PoolOptions) PoolOptions {
	if pool.MaxOpen < 1 {
		pool.MaxOpen = 25
	}
	if pool.MaxIdle < 0 {
		pool.MaxIdle = 0
	} else if pool.MaxIdle == 0 {
		pool.MaxIdle = 5
	}
	if pool.MaxIdle > pool.MaxOpen {
		pool.MaxIdle = pool.MaxOpen
	}
	if pool.MaxLifetime <= 0 {
		pool.MaxLifetime = 5 * time.Minute
	}
	if pool.MaxIdleTime <= 0 {
		pool.MaxIdleTime = time.Minute
	}
	return pool
}

func sqlitePath(rawURL, dataDir string) (string, error) {
	value := strings.TrimSpace(rawURL)
	if value == "" || value == "{data_dir}/db/server.db" {
		if dataDir == "" {
			return "", errors.New("server.database.url: missing data directory")
		}
		return filepath.Join(dataDir, "db", "server.db"), nil
	}
	if strings.Contains(value, ";") || strings.HasPrefix(strings.ToLower(value), "jdbc:") {
		return "", errors.New("server.database.url: unsupported connection string; use the URL form")
	}
	if strings.HasPrefix(strings.ToLower(value), "file:") {
		parsed, err := url.Parse(value)
		if err != nil || parsed.Scheme != "file" || parsed.Host != "" && parsed.Host != "localhost" || parsed.RawQuery != "" {
			return "", errors.New("server.database.url: unsupported SQLite URL; use a file path or file: URL")
		}
		value = parsed.Path
	}
	if strings.Contains(value, "://") {
		return "", errors.New("server.database.url: unsupported SQLite URL; use a file path or file: URL")
	}
	value = strings.ReplaceAll(value, "{data_dir}", dataDir)
	if !filepath.IsAbs(value) {
		absolute, err := filepath.Abs(value)
		if err != nil {
			return "", fmt.Errorf("resolve server.database.url: %w", err)
		}
		value = absolute
	}
	return value, nil
}

func libSQLConnector(rawURL, separateToken string) (driver.Connector, error) {
	parsed, err := url.Parse(strings.TrimSpace(rawURL))
	if err != nil || parsed.Hostname() == "" || parsed.User != nil || parsed.Fragment != "" {
		return nil, errors.New("server.database.url: invalid connection string; use the URL form")
	}
	if parsed.Scheme != "libsql" && parsed.Scheme != "https" && parsed.Scheme != "http" {
		return nil, errors.New("server.database.url: invalid connection scheme; use libsql:// or https://")
	}
	if parsed.Scheme == "http" {
		allowed, err := isPrivateDatabaseHost(parsed.Hostname())
		if err != nil || !allowed {
			return nil, errors.New("server.database.url: unencrypted HTTP is allowed only for a private host")
		}
	}
	query := parsed.Query()
	urlToken := query.Get("authToken")
	if urlToken == "" {
		urlToken = query.Get("auth_token")
	}
	if query.Get("jwt") != "" {
		return nil, errors.New("server.database.url: unsupported credential option; use authToken or server.database.token")
	}
	query.Del("authToken")
	query.Del("auth_token")
	query.Del("tls")
	parsed.RawQuery = query.Encode()
	token := urlToken
	if token == "" {
		token = separateToken
	}
	options := []libsql.Option{libsql.WithTls(parsed.Scheme != "http")}
	if token != "" {
		options = append(options, libsql.WithAuthToken(token))
	}
	connector, err := libsql.NewConnector(parsed.String(), options...)
	if err != nil {
		return nil, errors.New("server.database.url: invalid connection string; use the URL form")
	}
	return connector, nil
}

func isPrivateDatabaseHost(host string) (bool, error) {
	if address, err := netip.ParseAddr(host); err == nil {
		return address.IsPrivate() || address.IsLoopback(), nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	addresses, err := net.DefaultResolver.LookupIPAddr(ctx, host)
	if err != nil || len(addresses) == 0 {
		return false, err
	}
	for _, address := range addresses {
		parsed, ok := netip.AddrFromSlice(address.IP)
		if !ok || (!parsed.IsPrivate() && !parsed.IsLoopback()) {
			return false, nil
		}
	}
	return true, nil
}

type CacheOptions struct {
	Type          string
	URL           string
	Host          string
	Port          int
	Username      string
	Password      string
	Database      int
	TLS           bool
	TLSSkipVerify bool
	TLSCA         string
	TLSCert       string
	TLSKey        string
	ConfigDir     string
	PoolSize      int
	MinIdle       int
	Timeout       time.Duration
}

// OpenCache creates the configured Valkey/Redis client. A configured but
// unreachable cache is returned alongside its ping error so callers can keep
// the client for recovery and use the documented database fallback meanwhile.
func OpenCache(options CacheOptions) (redis.UniversalClient, error) {
	typeName := strings.ToLower(strings.TrimSpace(options.Type))
	switch connectionScheme(options.URL) {
	case "redis", "rediss":
		typeName = "redis"
	case "valkey", "valkeys":
		typeName = "valkey"
	}
	switch connectionScheme(options.URL) {
	case "redis", "rediss":
		typeName = "redis"
	case "valkey", "valkeys":
		typeName = "valkey"
	}
	if typeName == "" || typeName == "memory" || typeName == "none" {
		return nil, nil
	}
	if typeName != "redis" && typeName != "valkey" {
		return nil, errors.New("server.cache.type: unsupported cache type")
	}
	clientOptions, requestedTLS, err := cacheClientOptions(options)
	if err != nil {
		return nil, err
	}
	if requestedTLS {
		tlsSettings, err := cacheTLSConfig(options, clientOptions.Addr)
		if err != nil {
			return nil, err
		}
		clientOptions.TLSConfig = tlsSettings
	}
	if options.PoolSize > 0 {
		clientOptions.PoolSize = options.PoolSize
	}
	if options.MinIdle > 0 {
		clientOptions.MinIdleConns = options.MinIdle
	}
	if options.Timeout > 0 {
		clientOptions.DialTimeout = options.Timeout
		clientOptions.ReadTimeout = options.Timeout
		clientOptions.WriteTimeout = options.Timeout
	}
	client := redis.NewClient(clientOptions)
	timeout := options.Timeout
	if timeout <= 0 {
		timeout = 5 * time.Second
	}
	ctx, cancel := context.WithTimeout(context.Background(), timeout)
	err = client.Ping(ctx).Err()
	cancel()
	if err != nil {
		return client, fmt.Errorf("cache connection failed")
	}
	return client, nil
}

func connectionScheme(value string) string {
	value = strings.TrimSpace(value)
	separator := strings.Index(value, "://")
	if separator < 1 {
		if strings.HasPrefix(strings.ToLower(strings.TrimSpace(value)), "file:") {
			return "file"
		}
		return ""
	}
	return strings.ToLower(value[:separator])
}

func cacheClientOptions(options CacheOptions) (*redis.Options, bool, error) {
	if strings.TrimSpace(options.URL) == "" {
		if strings.TrimSpace(options.Host) == "" || options.Port < 1 || options.Port > 65535 {
			return nil, false, errors.New("server.cache: invalid host or port")
		}
		tlsEnabled := options.TLS
		return &redis.Options{Addr: net.JoinHostPort(options.Host, strconv.Itoa(options.Port)), Username: options.Username, Password: options.Password, DB: options.Database}, tlsEnabled, nil
	}
	urlValue := strings.TrimSpace(options.URL)
	separator := strings.Index(urlValue, "://")
	if separator < 1 {
		return nil, false, errors.New("server.cache.url: invalid connection string; use the URL form")
	}
	scheme := strings.ToLower(urlValue[:separator])
	switch scheme {
	case "valkey":
		scheme = "redis"
	case "valkeys":
		scheme = "rediss"
	case "redis", "rediss":
	default:
		return nil, false, errors.New("server.cache.url: invalid connection scheme; use redis://, rediss://, valkey:// or valkeys://")
	}
	remainder := urlValue[separator+3:]
	userinfo := ""
	if at := strings.LastIndexByte(remainder, '@'); at >= 0 {
		userinfo = remainder[:at]
		remainder = remainder[at+1:]
	}
	parsed, err := url.Parse(scheme + "://" + remainder)
	if err != nil || parsed.Hostname() == "" || parsed.Fragment != "" {
		return nil, false, errors.New("server.cache.url: invalid connection string; use the URL form")
	}
	clientOptions := &redis.Options{Addr: parsed.Host, DB: options.Database, Username: options.Username, Password: options.Password}
	if parsed.Path != "" && parsed.Path != "/" {
		database, err := strconv.Atoi(strings.TrimPrefix(parsed.Path, "/"))
		if err != nil || database < 0 {
			return nil, false, errors.New("server.cache.url: invalid database number")
		}
		clientOptions.DB = database
	}
	if userinfo != "" {
		username, password, hasPassword := strings.Cut(userinfo, ":")
		if hasPassword {
			clientOptions.Username = decodeURLUserInfo(username)
			clientOptions.Password = decodeURLUserInfo(password)
		} else {
			clientOptions.Username = ""
			clientOptions.Password = decodeURLUserInfo(username)
		}
	}
	query := parsed.Query()
	tlsEnabled := scheme == "rediss" || options.TLS
	if tlsValue := query.Get("tls"); tlsValue != "" {
		parsedTLS, ok := parseConnectionBool(tlsValue)
		if !ok {
			return nil, false, errors.New("server.cache.url: invalid tls option")
		}
		tlsEnabled = parsedTLS
	}
	if db := query.Get("db"); db != "" {
		parsedDB, err := strconv.Atoi(db)
		if err != nil || parsedDB < 0 {
			return nil, false, errors.New("server.cache.url: invalid database number")
		}
		clientOptions.DB = parsedDB
	}
	return clientOptions, tlsEnabled, nil
}

func decodeURLUserInfo(value string) string {
	for index := 0; index < len(value); index++ {
		if value[index] != '%' {
			continue
		}
		if index+2 >= len(value) || !isHex(value[index+1]) || !isHex(value[index+2]) {
			return value
		}
	}
	decoded, err := url.PathUnescape(value)
	if err != nil {
		return value
	}
	return decoded
}

func isHex(value byte) bool {
	return value >= '0' && value <= '9' || value >= 'a' && value <= 'f' || value >= 'A' && value <= 'F'
}

func parseConnectionBool(value string) (bool, bool) {
	switch strings.ToLower(strings.TrimSpace(value)) {
	case "1", "true", "yes", "on", "enabled":
		return true, true
	case "0", "false", "no", "off", "disabled":
		return false, true
	default:
		return false, false
	}
}

func cacheTLSConfig(options CacheOptions, address string) (*tls.Config, error) {
	serverName, _, err := net.SplitHostPort(address)
	if err != nil {
		serverName = address
	}
	settings := &tls.Config{MinVersion: tls.VersionTLS12, ServerName: serverName, InsecureSkipVerify: options.TLSSkipVerify}
	if options.TLSCA != "" {
		path := resolveCacheTLSPath(options.ConfigDir, options.TLSCA)
		content, err := os.ReadFile(path)
		if err != nil {
			return nil, fmt.Errorf("read server.cache.tls_ca: %w", err)
		}
		pool := x509.NewCertPool()
		if !pool.AppendCertsFromPEM(content) {
			return nil, errors.New("server.cache.tls_ca: invalid CA certificate")
		}
		settings.RootCAs = pool
		settings.InsecureSkipVerify = false
	}
	if options.TLSCert != "" || options.TLSKey != "" {
		if options.TLSCert == "" || options.TLSKey == "" {
			return nil, errors.New("server.cache.tls_cert and server.cache.tls_key must be set together")
		}
		cert, err := tls.LoadX509KeyPair(resolveCacheTLSPath(options.ConfigDir, options.TLSCert), resolveCacheTLSPath(options.ConfigDir, options.TLSKey))
		if err != nil {
			return nil, errors.New("server.cache TLS client certificate could not be loaded")
		}
		settings.Certificates = []tls.Certificate{cert}
	}
	return settings, nil
}

func resolveCacheTLSPath(configDir, value string) string {
	if filepath.IsAbs(value) {
		return value
	}
	return filepath.Join(configDir, "ssl", value)
}
