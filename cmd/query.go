package cmd

import (
	"database/sql"
	"encoding/json"
	"fmt"
	"strings"
	"text/tabwriter"

	"github.com/spf13/cobra"

	"github.com/jdeepd/arcxp-media/internal/source"
)

func init() {
	var (
		asJSON        bool
		useMySQL      bool
		mysqlDSN      string
		useTunnel     bool
		sshHost       string
		sshUser       string
		sshKey             string
		sshPassphrase      string
		sshPassword        string
		sshKnownHosts      string
		sshInsecureHostKey bool
	)

	cmd := &cobra.Command{
		Use:   "query <sql>",
		Short: "Run an ad-hoc SQL query against media.db (or WordPress MySQL with --mysql)",
		Args:  cobra.ExactArgs(1),
		RunE: func(cmd *cobra.Command, args []string) error {
			sqlText := strings.TrimSpace(args[0])
			if sqlText == "" {
				return fmt.Errorf("empty SQL query")
			}

			var db *sql.DB
			if useMySQL {
				var sshCfg *source.SSHConfig
				if useTunnel {
					sshCfg = &source.SSHConfig{
						Host:                  sshHost,
						User:                  sshUser,
						KeyPath:               expandUserPath(sshKey),
						KeyPassphrase:         sshPassphrase,
						Password:              sshPassword,
						KnownHostsPath:        expandUserPath(sshKnownHosts),
						InsecureIgnoreHostKey: sshInsecureHostKey,
					}
				}
				ms, err := source.OpenMySQL(mysqlDSN, sshCfg)
				if err != nil {
					return err
				}
				defer ms.Close()
				db = ms.DB()
			} else {
				st, err := openStore()
				if err != nil {
					return err
				}
				defer st.Close()
				db = st.DB()
			}

			if !isReadOnlyQuery(sqlText) {
				res, err := db.ExecContext(cmd.Context(), sqlText)
				if err != nil {
					return err
				}
				n, _ := res.RowsAffected()
				fmt.Fprintf(cmd.OutOrStdout(), "OK (%d rows affected)\n", n)
				return nil
			}

			rows, err := db.QueryContext(cmd.Context(), sqlText)
			if err != nil {
				return err
			}
			defer rows.Close()

			cols, err := rows.Columns()
			if err != nil {
				return err
			}

			if asJSON {
				var out []map[string]any
				for rows.Next() {
					vals := make([]any, len(cols))
					ptrs := make([]any, len(cols))
					for i := range vals {
						ptrs[i] = &vals[i]
					}
					if err := rows.Scan(ptrs...); err != nil {
						return err
					}
					obj := make(map[string]any, len(cols))
					for i, c := range cols {
						if b, ok := vals[i].([]byte); ok {
							obj[c] = string(b)
						} else {
							obj[c] = vals[i]
						}
					}
					out = append(out, obj)
				}
				if err := rows.Err(); err != nil {
					return err
				}
				enc := json.NewEncoder(cmd.OutOrStdout())
				enc.SetIndent("", "  ")
				return enc.Encode(out)
			}

			tw := tabwriter.NewWriter(cmd.OutOrStdout(), 0, 2, 2, ' ', 0)
			fmt.Fprintln(tw, strings.Join(cols, "\t"))
			for rows.Next() {
				vals := make([]any, len(cols))
				ptrs := make([]any, len(cols))
				for i := range vals {
					ptrs[i] = &vals[i]
				}
				if err := rows.Scan(ptrs...); err != nil {
					return err
				}
				strs := make([]string, len(cols))
				for i, v := range vals {
					switch x := v.(type) {
					case nil:
						strs[i] = "NULL"
					case []byte:
						strs[i] = string(x)
					default:
						strs[i] = fmt.Sprint(x)
					}
				}
				fmt.Fprintln(tw, strings.Join(strs, "\t"))
			}
			if err := rows.Err(); err != nil {
				return err
			}
			return tw.Flush()
		},
	}

	f := cmd.Flags()
	f.BoolVar(&asJSON, "json", false, "Emit JSON array output")
	f.BoolVar(&useMySQL, "mysql", false, "Run query against WordPress MySQL/MariaDB instead of local media.db")
	f.StringVar(&mysqlDSN, "dsn", cfg.MySQLDSN, "MySQL DSN; prefer ARCXP_MEDIA_MYSQL_DSN/.env to avoid exposing secrets in ps")
	f.BoolVar(&useTunnel, "tunnel", false, "Dial MySQL through SSH bastion (ARCXP_MEDIA_SSH_*)")
	f.StringVar(&sshHost, "ssh-host", cfg.SSHHost, "SSH bastion host[:port] (ARCXP_MEDIA_SSH_HOST)")
	f.StringVar(&sshUser, "ssh-user", cfg.SSHUser, "SSH bastion user (ARCXP_MEDIA_SSH_USER)")
	f.StringVar(&sshKey, "ssh-key", cfg.SSHKeyPath, "SSH private key path (ARCXP_MEDIA_SSH_KEY)")
	f.StringVar(&sshPassphrase, "ssh-passphrase", cfg.SSHKeyPassphrase, "SSH key passphrase; prefer ARCXP_MEDIA_SSH_KEY_PASSPHRASE/.env")
	f.StringVar(&sshPassword, "ssh-password", cfg.SSHPassword, "SSH password; prefer ARCXP_MEDIA_SSH_PASSWORD/.env")
	f.StringVar(&sshKnownHosts, "ssh-known-hosts", cfg.SSHKnownHosts, "Path to SSH known_hosts file for host key verification (default ~/.ssh/known_hosts) (ARCXP_MEDIA_SSH_KNOWN_HOSTS)")
	f.BoolVar(&sshInsecureHostKey, "ssh-insecure-host-key", cfg.SSHInsecureHostKey, "Disable SSH host key verification (INSECURE; use only when known_hosts is unavailable)")

	rootCmd.AddCommand(cmd)
}

// isReadOnlyQuery classifies SQL statements for choosing QueryContext vs ExecContext.
// Strips leading whitespace and SQL comments (-- and /* ... */), treats PRAGMA assignments
// (containing '=') and CTE writes (WITH ... INSERT/UPDATE/DELETE/REPLACE) as writes.
func isReadOnlyQuery(sqlText string) bool {
	s := stripLeadingSQLComments(sqlText)
	if s == "" {
		return false
	}

	kw, rest := firstSQLKeyword(s)
	switch kw {
	case "SELECT", "SHOW", "EXPLAIN", "DESCRIBE", "DESC", "VALUES":
		return true
	case "PRAGMA":
		// PRAGMA key = val is a mutating directive; PRAGMA key or PRAGMA fn(...) is read-only.
		return !strings.Contains(rest, "=")
	case "WITH":
		return !cteHasTopLevelWrite(s)
	default:
		return false
	}
}

func stripLeadingSQLComments(s string) string {
	for {
		s = strings.TrimSpace(s)
		if strings.HasPrefix(s, "--") {
			if nl := strings.IndexByte(s, '\n'); nl >= 0 {
				s = s[nl+1:]
				continue
			}
			return ""
		}
		if strings.HasPrefix(s, "/*") {
			if end := strings.Index(s[2:], "*/"); end >= 0 {
				s = s[2+end+2:]
				continue
			}
			return ""
		}
		return s
	}
}

func firstSQLKeyword(s string) (kw, rest string) {
	i := 0
	for i < len(s) && ((s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z') || s[i] == '_') {
		i++
	}
	return strings.ToUpper(s[:i]), strings.TrimSpace(s[i:])
}

// cteHasTopLevelWrite scans a WITH statement at parenthesis depth 0 (skipping comments and
// string literals) and returns true if its main statement verb is INSERT/UPDATE/DELETE/REPLACE.
func cteHasTopLevelWrite(s string) bool {
	depth := 0
	inSingle := false
	inDouble := false
	i := 0
	for i < len(s) {
		ch := s[i]
		if inSingle {
			if ch == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i += 2
					continue
				}
				inSingle = false
			}
			i++
			continue
		}
		if inDouble {
			if ch == '"' {
				if i+1 < len(s) && s[i+1] == '"' {
					i += 2
					continue
				}
				inDouble = false
			}
			i++
			continue
		}
		if ch == '-' && i+1 < len(s) && s[i+1] == '-' {
			if nl := strings.IndexByte(s[i:], '\n'); nl >= 0 {
				i += nl + 1
				continue
			}
			return false
		}
		if ch == '/' && i+1 < len(s) && s[i+1] == '*' {
			if end := strings.Index(s[i+2:], "*/"); end >= 0 {
				i += 2 + end + 2
				continue
			}
			return false
		}
		switch ch {
		case '\'':
			inSingle = true
			i++
		case '"':
			inDouble = true
			i++
		case '(':
			depth++
			i++
		case ')':
			if depth > 0 {
				depth--
			}
			i++
		default:
			if depth == 0 && ((ch >= 'a' && ch <= 'z') || (ch >= 'A' && ch <= 'Z')) {
				start := i
				for i < len(s) && ((s[i] >= 'a' && s[i] <= 'z') || (s[i] >= 'A' && s[i] <= 'Z') || s[i] == '_') {
					i++
				}
				word := strings.ToUpper(s[start:i])
				switch word {
				case "INSERT", "UPDATE", "DELETE", "REPLACE":
					return true
				case "SELECT":
					return false
				}
			} else {
				i++
			}
		}
	}
	return false
}
