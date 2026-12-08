package connectors

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/go-sql-driver/mysql"
)

const maxMySQLColumns = 256

func validMySQLIdentifier(name string) bool {
	return validText(name, MaxMySQLIdentifierBytes) && utf8.RuneCountInString(name) <= 64 && !strings.HasSuffix(name, " ")
}

func validMySQLTableName(name string) bool {
	return validMySQLIdentifier(name) && !strings.ContainsAny(name, "./\\")
}

func (p *Providers) newMySQLDB(def Definition) (*sql.DB, error) {
	config := def.Config
	if !validMySQLTableName(config.Database) || config.Port < 1 || config.Port > 65535 {
		return nil, ErrInput
	}
	clientTLS, err := p.tlsConfig(config.Host, config)
	if err != nil {
		return nil, err
	}
	settings := mysql.NewConfig()
	settings.User = def.Credentials.Username
	settings.Passwd = def.Credentials.Secret
	settings.DBName = config.Database
	settings.Net = "tcp"
	settings.Addr = net.JoinHostPort(config.Host, strconv.Itoa(config.Port))
	settings.TLS = clientTLS
	// AllowNativePasswords ensures compatibility with MySQL 5.6 / 5.7
	// (mysql_native_password) as well as MySQL 8.0+ (caching_sha2_password).
	settings.AllowNativePasswords = true
	settings.Timeout = 3 * time.Second
	settings.ReadTimeout = providerDeadline
	settings.WriteTimeout = providerDeadline
	settings.DialFunc = p.policy.DialContext
	settings.Logger = log.New(io.Discard, "", 0)
	connector, err := mysql.NewConnector(settings)
	if err != nil {
		return nil, ErrInput
	}
	db := sql.OpenDB(connector)
	db.SetMaxOpenConns(4)
	db.SetMaxIdleConns(2)
	db.SetConnMaxIdleTime(30 * time.Second)
	db.SetConnMaxLifetime(2 * time.Minute)
	return db, nil
}

// acquireMySQLDB reuses a version-bound *sql.DB via Governor when available,
// and falls back to a short-lived DB for ad-hoc probes without an ID.
func (p *Providers) acquireMySQLDB(def Definition) (*sql.DB, func(), error) {
	if p.governor != nil && def.ID != "" && def.Revision > 0 {
		res, err := p.governor.GetOrPutResource(def.ID, def.Revision, "mysql-db", func() (io.Closer, error) {
			return p.newMySQLDB(def)
		})
		if err != nil {
			return nil, nil, err
		}
		return res.(*sql.DB), func() {}, nil
	}
	db, err := p.newMySQLDB(def)
	if err != nil {
		return nil, nil, err
	}
	return db, func() { _ = db.Close() }, nil
}

func (p *Providers) readMySQLMetadata(ctx context.Context, def Definition, table string) (any, error) {
	db, release, err := p.acquireMySQLDB(def)
	if err != nil {
		return nil, err
	}
	defer release()
	if table == "" {
		return listMySQLTables(ctx, db, def.Config.Database)
	}
	return listMySQLColumns(ctx, db, def.Config.Database, table)
}

func detectMySQLVersion(ctx context.Context, db *sql.DB) ServerVersion {
	var raw string
	if err := db.QueryRowContext(ctx, "SELECT VERSION()").Scan(&raw); err != nil {
		return ServerVersion{}
	}
	return ParseServerVersion(raw)
}

func (p *Providers) queryMySQL(ctx context.Context, def Definition, query string, limit int) (any, error) {
	safeSQL, err := validateReadOnlySQL(query)
	if err != nil {
		return nil, err
	}
	if limit <= 0 {
		limit = DefaultQueryRows
	}
	if limit > MaxReadOnlyQueryRows {
		return nil, ErrInput
	}
	db, release, err := p.acquireMySQLDB(def)
	if err != nil {
		return nil, err
	}
	defer release()

	// Check server version for MySQL 5.6 / 5.7 vs 8.0+ compatibility:
	// - CTEs (WITH ...) require MySQL 8.0+
	// - START TRANSACTION READ ONLY requires MySQL 5.6.5+
	ver := detectMySQLVersion(ctx, db)
	upper := strings.ToUpper(strings.TrimSpace(safeSQL))
	if strings.HasPrefix(upper, "WITH") && ver.Major > 0 && !ver.SupportsMySQLCTE() {
		return nil, ErrInput
	}

	txOpts := &sql.TxOptions{ReadOnly: true}
	if ver.Major > 0 && !ver.SupportsMySQLReadOnlyTx() {
		txOpts.ReadOnly = false
	}
	tx, err := db.BeginTx(ctx, txOpts)
	if err != nil {
		return nil, mysqlReadError(err)
	}
	defer func() { _ = tx.Rollback() }()
	wrapped := fmt.Sprintf("SELECT * FROM (%s) AS _mcpguard_q LIMIT ?", safeSQL)
	rows, err := tx.QueryContext(ctx, wrapped, limit+1)
	if err != nil {
		return nil, mysqlReadError(err)
	}
	defer rows.Close()
	columns, err := rows.Columns()
	if err != nil {
		return nil, mysqlReadError(err)
	}
	resultRows := make([][]any, 0)
	totalBytes := 0
	truncated := false
	for rows.Next() {
		if len(resultRows) >= limit {
			truncated = true
			break
		}
		rawVals := make([]any, len(columns))
		ptrs := make([]any, len(columns))
		for i := range rawVals {
			ptrs[i] = &rawVals[i]
		}
		if err := rows.Scan(ptrs...); err != nil {
			return nil, ErrUnavailable
		}
		for i, v := range rawVals {
			if bs, ok := v.([]byte); ok {
				rawVals[i] = string(bs)
			}
		}
		b, err := json.Marshal(rawVals)
		if err != nil {
			return nil, ErrUnavailable
		}
		if totalBytes+len(b) > MaxReadOnlyQueryBytes {
			truncated = true
			break
		}
		totalBytes += len(b)
		resultRows = append(resultRows, rawVals)
	}
	if err := rows.Err(); err != nil {
		return nil, mysqlReadError(err)
	}
	return QueryResult{Columns: columns, Rows: resultRows, Truncated: truncated}, nil
}

func listMySQLTables(ctx context.Context, db *sql.DB, database string) (MySQLTablesResult, error) {
	// Portable across MySQL 5.6, 5.7, 8.0, and 8.4.
	// The first predicate allows normal dictionary lookup; the byte-exact
	// predicate keeps case or collation aliases from crossing database scope.
	rows, err := db.QueryContext(ctx, `SELECT TABLE_NAME FROM INFORMATION_SCHEMA.TABLES
		WHERE TABLE_SCHEMA = ? AND CAST(TABLE_SCHEMA AS BINARY) = CAST(? AS BINARY)
		AND TABLE_TYPE = 'BASE TABLE'
		ORDER BY CAST(TABLE_NAME AS BINARY) LIMIT ?`, database, database, maxTableNames+1)
	if err != nil {
		return MySQLTablesResult{}, mysqlReadError(err)
	}
	defer rows.Close()
	tables := make([]string, 0)
	for rows.Next() {
		var name string
		if err := rows.Scan(&name); err != nil || !validMySQLTableName(name) {
			return MySQLTablesResult{}, ErrUnavailable
		}
		tables = append(tables, name)
	}
	if err := rows.Err(); err != nil {
		return MySQLTablesResult{}, mysqlReadError(err)
	}
	truncated := len(tables) > maxTableNames
	if truncated {
		tables = tables[:maxTableNames]
	}
	return MySQLTablesResult{Database: database, Tables: tables, Truncated: truncated}, nil
}

func listMySQLColumns(ctx context.Context, db *sql.DB, database, table string) (MySQLColumnsResult, error) {
	rows, err := db.QueryContext(ctx, `SELECT c.COLUMN_NAME, c.DATA_TYPE, c.IS_NULLABLE, c.ORDINAL_POSITION
		FROM INFORMATION_SCHEMA.COLUMNS AS c
		JOIN INFORMATION_SCHEMA.TABLES AS t ON t.TABLE_SCHEMA = c.TABLE_SCHEMA AND t.TABLE_NAME = c.TABLE_NAME
		AND CAST(t.TABLE_SCHEMA AS BINARY) = CAST(c.TABLE_SCHEMA AS BINARY)
		AND CAST(t.TABLE_NAME AS BINARY) = CAST(c.TABLE_NAME AS BINARY)
		WHERE c.TABLE_SCHEMA = ? AND c.TABLE_NAME = ? AND t.TABLE_TYPE = 'BASE TABLE'
		AND CAST(c.TABLE_SCHEMA AS BINARY) = CAST(? AS BINARY) AND CAST(c.TABLE_NAME AS BINARY) = CAST(? AS BINARY)
		ORDER BY c.ORDINAL_POSITION LIMIT ?`, database, table, database, table, maxMySQLColumns+1)
	if err != nil {
		return MySQLColumnsResult{}, mysqlReadError(err)
	}
	defer rows.Close()
	columns := make([]MySQLColumn, 0)
	for rows.Next() {
		var column MySQLColumn
		var nullable string
		if err := rows.Scan(&column.Name, &column.DataType, &nullable, &column.OrdinalPosition); err != nil ||
			!validMySQLIdentifier(column.Name) || !validText(column.DataType, 64) ||
			column.OrdinalPosition < 1 || (nullable != "YES" && nullable != "NO") {
			return MySQLColumnsResult{}, ErrUnavailable
		}
		column.Nullable = nullable == "YES"
		columns = append(columns, column)
	}
	if err := rows.Err(); err != nil {
		return MySQLColumnsResult{}, mysqlReadError(err)
	}
	if len(columns) == 0 {
		return MySQLColumnsResult{}, ErrDenied
	}
	truncated := len(columns) > maxMySQLColumns
	if truncated {
		columns = columns[:maxMySQLColumns]
	}
	return MySQLColumnsResult{Database: database, Table: table, Columns: columns, Truncated: truncated}, nil
}

func mysqlReadError(err error) error {
	if errors.Is(err, ErrEgressDenied) {
		return ErrEgressDenied
	}
	if errors.Is(err, ErrDenied) {
		return ErrDenied
	}
	var serverError *mysql.MySQLError
	if errors.As(err, &serverError) {
		switch serverError.Number {
		case 1045:
			return ErrAuthFailed
		case 1044, 1049, 1142, 1143, 1290, 1792: // Account, database, table, column, or read-only transaction access denied.
			return ErrDenied
		}
	}
	return ErrUnavailable
}
