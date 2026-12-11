package main

import (
	"bufio"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"os"
	"sort"
	"strings"
	"text/tabwriter"

	"github.com/jackc/pgx/v5"
	"github.com/spf13/cobra"
)

type dbQueryResult struct {
	Columns []string `json:"columns"`
	Rows    [][]any  `json:"rows"`
	Count   int      `json:"count"`
}

func newEmuDBCmd() *cobra.Command {
	parent := &cobra.Command{
		Use:   "db",
		Short: "Inspect an instance's declared PostgreSQL databases via read-only queries",
	}
	parent.AddCommand(
		newEmuDBListCmd(),
		newEmuDBTablesCmd(),
		newEmuDBQueryCmd(),
		newEmuDBShellCmd(),
	)
	return parent
}

func newEmuDBListCmd() *cobra.Command {
	var name string
	var useWorktree bool
	c := &cobra.Command{
		Use:   "list",
		Short: "List declared database keys and connection endpoints for a running instance",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			desc, err := loadHealthyInstance(cmd, name, useWorktree)
			if err != nil {
				return err
			}
			keys := sortedDBKeys(desc.Endpoints.Databases)
			type entry struct {
				Key      string `json:"key"`
				Host     string `json:"host,omitempty"`
				Database string `json:"database,omitempty"`
				User     string `json:"user,omitempty"`
				URL      string `json:"url"`
			}
			out := make([]entry, 0, len(keys))
			for _, k := range keys {
				raw := desc.Endpoints.Databases[k]
				e := entry{Key: k, URL: raw}
				if u, pErr := url.Parse(raw); pErr == nil {
					e.Host = u.Host
					e.Database = strings.TrimPrefix(u.Path, "/")
					if u.User != nil {
						e.User = u.User.Username()
					}
				}
				out = append(out, e)
			}
			b, _ := json.MarshalIndent(map[string]any{"databases": out}, "", "  ")
			fmt.Println(string(b))
			return nil
		},
	}
	c.Flags().StringVar(&name, "name", "default", "Instance name (auto-scoped in linked git worktrees unless set)")
	c.Flags().BoolVar(&useWorktree, "worktree", false, "Scope instance name deterministically to the current directory/git worktree")
	return c
}

func newEmuDBTablesCmd() *cobra.Command {
	var name, dbKey, dbURL, format string
	var useWorktree bool
	c := &cobra.Command{
		Use:   "tables",
		Short: "List tables and approximate row counts in a read-only transaction",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			resolvedURL, resolvedKey, err := resolveDBConnectionURL(cmd, name, useWorktree, dbKey, dbURL)
			if err != nil {
				return err
			}
			_ = resolvedKey
			q := `SELECT n.nspname AS schema, c.relname AS table, COALESCE(pg_stat_get_live_tuples(c.oid), 0)::bigint AS approx_rows
FROM pg_class c
JOIN pg_namespace n ON n.oid = c.relnamespace
WHERE c.relkind IN ('r', 'p')
  AND n.nspname NOT IN ('pg_catalog', 'information_schema')
ORDER BY n.nspname, c.relname`
			res, err := executeReadOnlySQL(cmd.Context(), resolvedURL, q, 1000)
			if err != nil {
				return err
			}
			return writeDBQueryResult(os.Stdout, res, format)
		},
	}
	c.Flags().StringVar(&name, "name", "default", "Instance name (auto-scoped in linked git worktrees unless set)")
	c.Flags().BoolVar(&useWorktree, "worktree", false, "Scope instance name deterministically to the current directory/git worktree")
	c.Flags().StringVar(&dbKey, "key", "", "Declared database key (optional when the instance declares only one database)")
	c.Flags().StringVar(&dbURL, "url", "", "Explicit PostgreSQL connection URL (overrides running instance discovery)")
	c.Flags().StringVar(&format, "format", "table", "Output format (table | json)")
	return c
}

func newEmuDBQueryCmd() *cobra.Command {
	var name, dbKey, dbURL, sqlFlag, format string
	var useWorktree bool
	var limit int
	c := &cobra.Command{
		Use:   "query [SQL]",
		Short: "Execute a single read-only SQL query (SELECT / SHOW / EXPLAIN) against a database",
		Args:  cobra.MaximumNArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sqlText := strings.TrimSpace(sqlFlag)
			if sqlText == "" && len(args) == 1 {
				sqlText = strings.TrimSpace(args[0])
			}
			if sqlText == "" {
				fi, _ := os.Stdin.Stat()
				if fi != nil && (fi.Mode()&os.ModeCharDevice) == 0 {
					raw, _ := io.ReadAll(io.LimitReader(os.Stdin, 1<<20))
					sqlText = strings.TrimSpace(string(raw))
				}
			}
			if sqlText == "" {
				return fmt.Errorf("SQL query is required via positional arg, --sql, or stdin")
			}
			resolvedURL, _, err := resolveDBConnectionURL(cmd, name, useWorktree, dbKey, dbURL)
			if err != nil {
				return err
			}
			res, err := executeReadOnlySQL(cmd.Context(), resolvedURL, sqlText, limit)
			if err != nil {
				return err
			}
			return writeDBQueryResult(os.Stdout, res, format)
		},
	}
	c.Flags().StringVar(&name, "name", "default", "Instance name (auto-scoped in linked git worktrees unless set)")
	c.Flags().BoolVar(&useWorktree, "worktree", false, "Scope instance name deterministically to the current directory/git worktree")
	c.Flags().StringVar(&dbKey, "key", "", "Declared database key (optional when the instance declares only one database)")
	c.Flags().StringVar(&dbURL, "url", "", "Explicit PostgreSQL connection URL (overrides running instance discovery)")
	c.Flags().StringVar(&sqlFlag, "sql", "", "SQL statement to execute in read-only mode")
	c.Flags().StringVar(&format, "format", "table", "Output format (table | json)")
	c.Flags().IntVar(&limit, "limit", 200, "Maximum rows to display (0 = unlimited)")
	return c
}

func newEmuDBShellCmd() *cobra.Command {
	var name, dbKey, dbURL string
	var useWorktree bool
	var limit int
	c := &cobra.Command{
		Use:   "shell",
		Short: "Open an interactive read-only SQL session on an instance database",
		Args:  cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			resolvedURL, resolvedKey, err := resolveDBConnectionURL(cmd, name, useWorktree, dbKey, dbURL)
			if err != nil {
				return err
			}
			conn, err := pgx.Connect(cmd.Context(), resolvedURL)
			if err != nil {
				return fmt.Errorf("connecting to database %q: %w", resolvedKey, err)
			}
			defer conn.Close(context.Background())

			label := resolvedKey
			if label == "" {
				label = "postgres"
			}
			fmt.Fprintf(os.Stderr, "Connected read-only to %q. Commands: SQL statements (ending with ; or single line), \\dt (tables), \\q (quit).\n", label)
			scanner := bufio.NewScanner(os.Stdin)
			var buf strings.Builder
			for {
				if buf.Len() == 0 {
					fmt.Fprintf(os.Stdout, "%s (ro)> ", label)
				} else {
					fmt.Fprintf(os.Stdout, "%s (ro)-> ", label)
				}
				if !scanner.Scan() {
					break
				}
				line := strings.TrimSpace(scanner.Text())
				if line == "" && buf.Len() == 0 {
					continue
				}
				if buf.Len() == 0 {
					if line == `\q` || strings.EqualFold(line, "quit") || strings.EqualFold(line, "exit") {
						return nil
					}
					if line == `\dt` {
						line = `SELECT n.nspname AS schema, c.relname AS table FROM pg_class c JOIN pg_namespace n ON n.oid = c.relnamespace WHERE c.relkind IN ('r','p') AND n.nspname NOT IN ('pg_catalog','information_schema') ORDER BY 1,2;`
					}
				}
				if buf.Len() > 0 {
					buf.WriteByte(' ')
				}
				buf.WriteString(line)
				stmt := strings.TrimSpace(buf.String())
				if !strings.HasSuffix(stmt, ";") && !isSingleLineSQL(stmt) {
					continue
				}
				buf.Reset()
				stmt = strings.TrimSuffix(stmt, ";")
				res, qErr := executeReadOnlySQLConn(cmd.Context(), conn, stmt, limit)
				if qErr != nil {
					fmt.Fprintf(os.Stderr, "ERROR: %v\n", qErr)
					continue
				}
				_ = writeDBQueryResult(os.Stdout, res, "table")
			}
			return scanner.Err()
		},
	}
	c.Flags().StringVar(&name, "name", "default", "Instance name (auto-scoped in linked git worktrees unless set)")
	c.Flags().BoolVar(&useWorktree, "worktree", false, "Scope instance name deterministically to the current directory/git worktree")
	c.Flags().StringVar(&dbKey, "key", "", "Declared database key (optional when the instance declares only one database)")
	c.Flags().StringVar(&dbURL, "url", "", "Explicit PostgreSQL connection URL (overrides running instance discovery)")
	c.Flags().IntVar(&limit, "limit", 200, "Maximum rows per query")
	return c
}

func isSingleLineSQL(stmt string) bool {
	upper := strings.ToUpper(strings.TrimSpace(stmt))
	for _, kw := range []string{"SELECT ", "SHOW ", "EXPLAIN ", "WITH ", "TABLE ", "VALUES "} {
		if strings.HasPrefix(upper, kw) {
			return true
		}
	}
	return false
}

func resolveDBConnectionURL(cmd *cobra.Command, name string, useWorktree bool, dbKey, dbURL string) (string, string, error) {
	if strings.TrimSpace(dbURL) != "" {
		return strings.TrimSpace(dbURL), strings.TrimSpace(dbKey), nil
	}
	desc, err := loadHealthyInstance(cmd, name, useWorktree)
	if err != nil {
		return "", "", err
	}
	dbs := desc.Endpoints.Databases
	if len(dbs) == 0 {
		return "", "", fmt.Errorf("instance %q has no declared databases", desc.Name)
	}
	keys := sortedDBKeys(dbs)
	key := strings.TrimSpace(dbKey)
	if key == "" {
		if len(keys) == 1 {
			key = keys[0]
		} else {
			return "", "", fmt.Errorf("instance %q declares multiple databases %v; specify --key", desc.Name, keys)
		}
	}
	u, ok := dbs[key]
	if !ok || strings.TrimSpace(u) == "" {
		return "", "", fmt.Errorf("database key %q not found on instance %q (available: %v)", key, desc.Name, keys)
	}
	return u, key, nil
}

func sortedDBKeys(dbs map[string]string) []string {
	keys := make([]string, 0, len(dbs))
	for k := range dbs {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// executeReadOnlySQL connects to dbURL and runs sqlQuery inside a PostgreSQL
// READ ONLY transaction, rejecting any write/DDL statement natively at the engine level.
func executeReadOnlySQL(ctx context.Context, dbURL, sqlQuery string, limit int) (dbQueryResult, error) {
	conn, err := pgx.Connect(ctx, dbURL)
	if err != nil {
		return dbQueryResult{}, err
	}
	defer conn.Close(context.Background())
	return executeReadOnlySQLConn(ctx, conn, sqlQuery, limit)
}

func executeReadOnlySQLConn(ctx context.Context, conn *pgx.Conn, sqlQuery string, limit int) (dbQueryResult, error) {
	tx, err := conn.BeginTx(ctx, pgx.TxOptions{
		AccessMode:     pgx.ReadOnly,
		DeferrableMode: pgx.Deferrable,
	})
	if err != nil {
		return dbQueryResult{}, fmt.Errorf("starting read-only transaction: %w", err)
	}
	defer func() { _ = tx.Rollback(context.Background()) }()

	rows, err := tx.Query(ctx, sqlQuery)
	if err != nil {
		return dbQueryResult{}, err
	}
	defer rows.Close()

	fds := rows.FieldDescriptions()
	cols := make([]string, len(fds))
	for i, fd := range fds {
		cols[i] = fd.Name
	}

	var outRows [][]any
	for rows.Next() {
		vals, vErr := rows.Values()
		if vErr != nil {
			return dbQueryResult{}, vErr
		}
		outRows = append(outRows, vals)
		if limit > 0 && len(outRows) >= limit {
			break
		}
	}
	if err := rows.Err(); err != nil {
		return dbQueryResult{}, err
	}
	return dbQueryResult{
		Columns: cols,
		Rows:    outRows,
		Count:   len(outRows),
	}, nil
}

func writeDBQueryResult(w io.Writer, res dbQueryResult, format string) error {
	if strings.EqualFold(strings.TrimSpace(format), "json") {
		b, err := json.MarshalIndent(res, "", "  ")
		if err != nil {
			return err
		}
		_, err = fmt.Fprintln(w, string(b))
		return err
	}
	if len(res.Columns) == 0 {
		_, err := fmt.Fprintf(w, "(%d rows)\n", res.Count)
		return err
	}
	tw := tabwriter.NewWriter(w, 0, 2, 2, ' ', 0)
	_, _ = fmt.Fprintln(tw, strings.Join(res.Columns, "\t"))
	seps := make([]string, len(res.Columns))
	for i, c := range res.Columns {
		seps[i] = strings.Repeat("-", len(c))
	}
	_, _ = fmt.Fprintln(tw, strings.Join(seps, "\t"))
	for _, row := range res.Rows {
		cells := make([]string, len(row))
		for i, v := range row {
			cells[i] = formatSQLCell(v)
		}
		_, _ = fmt.Fprintln(tw, strings.Join(cells, "\t"))
	}
	_ = tw.Flush()
	_, err := fmt.Fprintf(w, "(%d rows)\n", res.Count)
	return err
}

func formatSQLCell(v any) string {
	if v == nil {
		return "NULL"
	}
	switch x := v.(type) {
	case []byte:
		return string(x)
	case [16]byte:
		return fmt.Sprintf("%x-%x-%x-%x-%x", x[0:4], x[4:6], x[6:8], x[8:10], x[10:16])
	default:
		return fmt.Sprintf("%v", x)
	}
}
