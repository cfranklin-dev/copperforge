package deploy

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"errors"
	"fmt"
	"hash"
	"io"
	"strconv"
	"strings"
	"sync"

	"copperforge/internal/compose"
)

// Managed PostgreSQL (issue #127). A project of the single-container type
// may turn on a database: each environment's node then runs one official
// postgres container for the app, in the coppersmith user's rootless
// Docker, started by the fixed container script before the app. Its data
// is in a named volume Copperforge never deletes; it sits on a Docker
// network shared only with the app's container and publishes no port.
// The password is generated on the node the first time (from /dev/urandom)
// and kept there in a coppersmith-owned file: Copperforge stores no
// database secret. The scripts below interpolate no setting: the major
// version reaches them only as the validated COPPERFORGE_DB_MAJOR value,
// and the app directory as a validated name (re-checked by the scripts).
//
// Everything of an app's database is named DBPrefix + <app directory>.
// App containers are "copperforge-<dir>" and static sites
// "copperforge-static-<dir>", and an app directory starts with a letter or
// digit, so no name starting with "copperforge_" can ever equal one of
// them, whatever the directories on the node.
//
// State that must survive deployments lives in ~/postgres/<dir> (DBState),
// outside ~/apps/<dir>, which every deployment replaces with the
// repository's files: a repository can neither plant nor wipe it.

// PostgresVersions are the PostgreSQL major versions a project's database
// can run, oldest first (DefaultPostgres is preselected). Each is the official
// Debian-based postgres:<major> image (not alpine: glibc's locales and
// collations, as on most PostgreSQL servers, and switching the variant
// later would change how existing text indexes sort).
var PostgresVersions = []int{16, 17, 18, 19}

// NewestPostgres is the newest major version offered (the last of
// PostgresVersions).
func NewestPostgres() int { return PostgresVersions[len(PostgresVersions)-1] }

// DefaultPostgres is the major version preselected for a new database. It
// trails NewestPostgres until the newest major has had point releases
// (19 went GA in November 2026, so 18 stays the default for now; 19 can
// still be chosen). It must be in PostgresVersions.
const DefaultPostgres = 18

// ValidPostgresMajor reports whether v is in PostgresVersions.
func ValidPostgresMajor(v int) bool {
	for _, m := range PostgresVersions {
		if m == v {
			return true
		}
	}
	return false
}

// PostgresImage is the image of a major version.
func PostgresImage(major int) string { return "postgres:" + strconv.Itoa(major) }

// Names and limits of the managed database.
const (
	// DBPrefix names an app's database container, its network and its
	// data volume (DBPrefix + app directory).
	DBPrefix = "copperforge_db-"
	// DBHost is the database's name on its network (a network alias:
	// container names may hold characters host names may not).
	DBHost = "db"
	// DBUser and DBName are the database's user and database.
	DBUser = "app"
	DBName = "app"

	// NightlyKeep and PreDeployKeep are how many nightly and pre-deploy
	// dumps each environment keeps on its node (the newest).
	NightlyKeep   = 7
	PreDeployKeep = 5
	// NightlyBackupHour is the UTC hour from which the nightly backup of
	// each environment runs (once per day).
	NightlyBackupHour = 3

	// DBBackupTimeout bounds a pre-deploy or nightly dump on the node and
	// DBDumpTimeout a dump for download (seconds).
	DBBackupTimeout = 30 * 60
	DBDumpTimeout   = 30 * 60
	// MaxDumpBytes caps a downloaded dump.
	MaxDumpBytes int64 = 2 << 30

	// DBNoDatabase is the exit code of DBBackupScript and DBDumpScript
	// when no database container runs for the app on the node.
	DBNoDatabase = 3
)

// DBResource is the name of an app directory's database container,
// network and volume.
func DBResource(dir string) string { return DBPrefix + dir }

// DBState is an app directory's database folder on a node, relative to
// coppersmith's home: password, major (the version marker), db.env,
// app.env and dumps/.
func DBState(dir string) string { return "postgres/" + dir }

// DBEnvNames are the variables the app container gets when the database
// is on; they override the same names in the app's .env.
var DBEnvNames = compose.DBEnvNames

// versionCase is PostgresVersions as a shell case pattern ("16|17|18").
func versionCase(keep func(int) bool) string {
	var out []string
	for _, v := range PostgresVersions {
		if keep(v) {
			out = append(out, strconv.Itoa(v))
		}
	}
	if len(out) == 0 {
		return "none"
	}
	return strings.Join(out, "|")
}

// dbPrelude defines the container script's database functions. db_check
// runs before anything changes and refuses what Copperforge cannot do; db_up
// runs after the image built and before the old app stops: it makes the
// password (first time), the network and the database container, waits
// until PostgreSQL accepts connections and writes the app's environment.
// No command line carries the password (printf is a shell builtin).
func dbPrelude() string {
	return `major="${COPPERFORGE_DB_MAJOR:-}"
state="$HOME/postgres/$dir"
db_check() {
  case "$major" in
    ` + versionCase(func(int) bool { return true }) + `) ;;
    *) echo "PostgreSQL $major is not offered: choose a version under Deployment settings." >&2; exit 1 ;;
  esac
  docker volume inspect "$db" >/dev/null 2>&1 || return 0
  have=""
  if [ -f "$state/major" ]; then have=$(tr -dc 0-9 < "$state/major"); fi
  if [ -z "$have" ]; then
    echo "The database volume $db exists, but ~/postgres/$dir/major, which records the PostgreSQL version its data was created with, is missing. Write that version into the file on the node (as coppersmith, from the Shell tab), then deploy again. Nothing was changed." >&2
    exit 1
  fi
  if [ "$have" != "$major" ]; then
    echo "This app's database holds PostgreSQL $have data (volume $db), and this deployment asks for PostgreSQL $major. Copperforge never upgrades or downgrades a database: choose PostgreSQL $have again under Deployment settings, or upgrade by hand (pg_dump, then restore into the new version; see the documentation). If the database is empty and may be thrown away, remove the volume on the node instead: docker rm -f $db && docker volume rm $db (this deletes its data). Nothing was changed." >&2
    exit 1
  fi
  if [ ! -s "$state/password" ]; then
    echo "The database volume $db exists, but its password file ~/postgres/$dir/password is missing, and a new password would not match the database. Restore the file on the node (as coppersmith), or set a new password in the database and write it there, then deploy again. Nothing was changed." >&2
    exit 1
  fi
}
db_up() {
  mkdir -p "$state/dumps"
  chmod 700 "$HOME/postgres" "$state" "$state/dumps"
  if [ ! -s "$state/password" ]; then
    (umask 077 && head -c 32 /dev/urandom | od -An -vtx1 | tr -d ' \n' > "$state/password")
    echo "Generated the database password on the node: ~/postgres/$dir/password"
  fi
  pw=$(tr -d '\n' < "$state/password")
  case "$pw" in
    *[!0-9a-f]*|"") echo "~/postgres/$dir/password must hold one line of lowercase hex characters (Copperforge writes 64)." >&2; exit 1 ;;
  esac
  (umask 077 && printf 'POSTGRES_USER=` + DBUser + `\nPOSTGRES_DB=` + DBName + `\nPOSTGRES_PASSWORD=%s\n' "$pw" > "$state/db.env")
  docker network inspect "$db" >/dev/null 2>&1 || docker network create "$db" >/dev/null
  image="postgres:$major"
  if ! docker pull -q "$image" >/dev/null; then
    docker image inspect "$image" >/dev/null 2>&1 || { echo "Could not pull $image." >&2; exit 1; }
    echo "Could not pull $image; using the copy on the node"
  fi
  case "$major" in
    ` + versionCase(func(v int) bool { return v < 18 }) + `) mnt=/var/lib/postgresql/data ;;
    *) mnt=/var/lib/postgresql ;;
  esac
  want="$(docker image inspect -f '{{.Id}}' "$image") true"
  if [ "$(docker container inspect -f '{{.Image}} {{.State.Running}}' "$db" 2>/dev/null || true)" = "$want" ]; then
    echo "PostgreSQL $major is running as $db"
  else
    docker rm -f "$db" >/dev/null 2>&1 || true
    printf '%s\n' "$major" > "$state/major"
    docker run -d --name "$db" --restart unless-stopped --network "$db" --network-alias ` + DBHost + ` \
      --env-file "$state/db.env" -v "$db:$mnt" "$image" >/dev/null
    echo "Started PostgreSQL $major as $db (data in the volume $db, network $db, no published port)"
  fi
  i=0
  until docker exec "$db" pg_isready -q -h 127.0.0.1 -p 5432 -U ` + DBUser + ` -d ` + DBName + ` >/dev/null 2>&1; do
    i=$((i + 1))
    if [ "$i" -ge 120 ]; then
      echo "PostgreSQL did not accept connections within two minutes; its last log lines:" >&2
      docker logs --tail 30 "$db" 2>&1 || true
      exit 1
    fi
    sleep 1
  done
  db_env
}
# db_env writes the app's environment from its .env and the password ($pw).
db_env() {
  (umask 077 && {
    if [ -f .env ] && [ ! -L .env ]; then
      grep -Ev '^[[:space:]]*(` + strings.Join(DBEnvNames, "|") + `)[[:space:]]*(=|$)' .env || true
    fi
    printf 'DATABASE_URL=postgres://` + DBUser + `:%s@` + DBHost + `:5432/` + DBName + `?sslmode=disable\nPGHOST=` + DBHost + `\nPGPORT=5432\nPGUSER=` + DBUser + `\nPGPASSWORD=%s\nPGDATABASE=` + DBName + `\nPGSSLMODE=disable\n' "$pw" "$pw"
  } > "$state/app.env")
}
`
}

// dbArgCheck validates a database script's app directory argument ($1)
// again on the node.
const dbArgCheck = `dir=$1
case "$dir" in
  ""|[!a-z0-9]*|*[!a-z0-9._-]*|*..*) echo "invalid app directory" >&2; exit 1 ;;
esac
db="` + DBPrefix + `$dir"
dumps="$HOME/postgres/$dir/dumps"
if [ "$(docker container inspect -f '{{.State.Running}}' "$db" 2>/dev/null || true)" != true ]; then
  echo "No database runs for ~/apps/$dir on this node ($db is not running)."
  exit 3
fi
mkdir -p "$dumps"
chmod 700 "$dumps"
# Dumps a canceled run left behind (a kill skips the EXIT trap).
find "$dumps" -maxdepth 1 -name '.tmp-*' -mmin +240 -exec rm -f {} + 2>/dev/null || true
`

// dbPgDump writes a custom-format dump of the app's database to stdout,
// inside its container (the password from the container's own
// environment, never a command line).
const dbPgDump = `docker exec "$db" sh -c 'PGPASSWORD="$POSTGRES_PASSWORD" exec pg_dump -U ` + DBUser + ` -d ` + DBName + ` -Fc'`

// DBBackupScript dumps an app's database on its node into
// ~/postgres/<dir>/dumps/<kind>-<UTC time>.dump (a temporary name first)
// and keeps the newest of that kind. $1 is the app directory, $2 the kind:
// predeploy (PreDeployKeep kept) or nightly (NightlyKeep kept). It exits
// DBNoDatabase when no database container runs (nothing to back up).
var DBBackupScript = dbArgCheck + `case "$2" in
  predeploy) keep=` + strconv.Itoa(PreDeployKeep) + ` ;;
  nightly) keep=` + strconv.Itoa(NightlyKeep) + ` ;;
  *) echo "invalid backup kind" >&2; exit 1 ;;
esac
name="$2-$(date -u +%Y%m%dT%H%M%SZ).dump"
tmp="$dumps/.tmp-$name"
trap 'rm -f "$tmp"' EXIT
if ! ` + dbPgDump + ` > "$tmp"; then
  echo "pg_dump failed: no backup was saved." >&2
  exit 1
fi
mv "$tmp" "$dumps/$name"
echo "Saved ~/postgres/$dir/dumps/$name ($(wc -c < "$dumps/$name" | tr -d ' ') bytes)"
ls -1 "$dumps" | grep -E "^$2-[0-9]{8}T[0-9]{6}Z\.dump\$" | sort -r | tail -n +$((keep + 1)) | while read -r f; do
  rm -f "$dumps/$f"
  echo "Removed the older backup $f"
done
`

// DBDumpScript makes a fresh dump of an app's database for download ($1:
// the app directory). The dump goes to a temporary file in the dumps
// folder first, so a failed pg_dump is reported before anything is sent;
// then the script prints "DUMP <size> <sha256>", the dump as base64 lines
// prefixed "D:", and "END" (DumpReceiver decodes it), and removes the file.
var DBDumpScript = dbArgCheck + `tmp="$dumps/.tmp-download-$(date -u +%Y%m%dT%H%M%SZ)-$$"
trap 'rm -f "$tmp"' EXIT
if ! ` + dbPgDump + ` > "$tmp"; then
  echo "pg_dump failed." >&2
  exit 1
fi
echo "DUMP $(wc -c < "$tmp" | tr -d ' ') $(sha256sum "$tmp" | cut -d ' ' -f 1)"
base64 "$tmp" | sed 's/^/D:/'
echo "END"
`

// maxDumpLine bounds a line of DBDumpScript's output (base64 lines are 78
// bytes).
const maxDumpLine = 64 << 10

// maxDumpMessages bounds the non-dump output DumpReceiver keeps.
const maxDumpMessages = 4 << 10

// DumpReceiver decodes DBDumpScript's output as it arrives, in pieces cut
// anywhere (it is an app exec's output sink, written from the node hub's
// read loop: Write only decodes into W, a file in the data directory). A
// dump over Max, a malformed line or a failed write stops the transfer
// (Stop is called once; it should cancel the exec). Other lines (errors
// of docker or pg_dump) are kept, capped, for Messages.
type DumpReceiver struct {
	W    io.Writer
	Max  int64
	Stop func()

	mu      sync.Mutex
	part    []byte // an unfinished line
	carry   []byte // base64 characters not yet a multiple of four
	header  bool
	ended   bool
	size    int64
	sum     string
	n       int64
	h       hash.Hash
	msgs    []byte
	err     error
	stopped bool
}

// Write implements io.Writer; it never returns an error (the exec sink
// ignores them), Finish reports it.
func (r *DumpReceiver) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err != nil {
		return len(p), nil
	}
	r.part = append(r.part, p...)
	for {
		i := bytes.IndexByte(r.part, '\n')
		if i < 0 {
			break
		}
		r.line(r.part[:i])
		r.part = r.part[i+1:]
		if r.err != nil {
			r.part = nil
			return len(p), nil
		}
	}
	if len(r.part) > maxDumpLine {
		r.fail(errors.New("the node sent an overlong line"))
	}
	r.part = append([]byte(nil), r.part...) // drop the consumed prefix
	return len(p), nil
}

func (r *DumpReceiver) fail(err error) {
	if r.err == nil {
		r.err = err
	}
	if !r.stopped && r.Stop != nil {
		r.stopped = true
		r.Stop()
	}
}

func (r *DumpReceiver) line(b []byte) {
	b = bytes.TrimSuffix(b, []byte("\r"))
	switch {
	case bytes.HasPrefix(b, []byte("D:")):
		if !r.header || r.ended {
			r.fail(errors.New("the node sent dump data outside the dump"))
			return
		}
		r.data(b[2:])
	case bytes.HasPrefix(b, []byte("DUMP ")) && !r.header:
		f := strings.Fields(string(b[5:]))
		if len(f) != 2 {
			r.fail(errors.New("the node sent a malformed dump header"))
			return
		}
		size, err := strconv.ParseInt(f[0], 10, 64)
		if _, herr := hex.DecodeString(f[1]); err != nil || size < 0 || herr != nil || len(f[1]) != 64 {
			r.fail(errors.New("the node sent a malformed dump header"))
			return
		}
		if size > r.Max {
			r.fail(fmt.Errorf("the dump is %s, more than the %s Copperforge accepts", sizeText(size), sizeText(r.Max)))
			return
		}
		r.header, r.size, r.sum, r.h = true, size, strings.ToLower(f[1]), sha256.New()
	case string(b) == "END" && r.header && !r.ended:
		if len(r.carry) > 0 {
			r.fail(errors.New("the dump's base64 ended in the middle of a group"))
			return
		}
		r.ended = true
	default:
		if room := maxDumpMessages - len(r.msgs); room > 0 {
			b = append(b, '\n')
			r.msgs = append(r.msgs, b[:min(len(b), room)]...)
		}
	}
}

func (r *DumpReceiver) data(b []byte) {
	r.carry = append(r.carry, b...)
	n := len(r.carry) / 4 * 4
	if n == 0 {
		return
	}
	buf := make([]byte, base64.StdEncoding.DecodedLen(n))
	got, err := base64.StdEncoding.Decode(buf, r.carry[:n])
	if err != nil {
		r.fail(errors.New("the node sent invalid base64"))
		return
	}
	r.carry = append(r.carry[:0], r.carry[n:]...)
	r.n += int64(got)
	if r.n > r.size {
		r.fail(errors.New("the node sent more than the dump's announced size"))
		return
	}
	r.h.Write(buf[:got])
	if _, err := r.W.Write(buf[:got]); err != nil {
		r.fail(fmt.Errorf("save the dump: %w", err))
	}
}

// Finish checks that the whole dump arrived intact and returns its size.
func (r *DumpReceiver) Finish() (int64, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.err == nil && len(r.part) > 0 {
		r.line(r.part)
		r.part = nil
	}
	switch {
	case r.err != nil:
		return 0, r.err
	case !r.header:
		return 0, errors.New("no dump arrived")
	case !r.ended:
		return 0, errors.New("the dump was cut off")
	case r.n != r.size:
		return 0, fmt.Errorf("got %d of the dump's %d bytes", r.n, r.size)
	case hex.EncodeToString(r.h.Sum(nil)) != r.sum:
		return 0, errors.New("the dump's checksum does not match")
	}
	return r.n, nil
}

// Err is why the receiver stopped the transfer (nil while it accepts it).
func (r *DumpReceiver) Err() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.err
}

// Messages is the other output the node sent (errors), trimmed.
func (r *DumpReceiver) Messages() string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return strings.TrimSpace(string(r.msgs))
}

// sizeText is a byte count for people.
func sizeText(n int64) string {
	switch {
	case n >= 1<<30:
		return fmt.Sprintf("%.1f GiB", float64(n)/(1<<30))
	case n >= 1<<20:
		return fmt.Sprintf("%.1f MiB", float64(n)/(1<<20))
	case n >= 1<<10:
		return fmt.Sprintf("%d KiB", (n+1023)/1024)
	}
	return fmt.Sprintf("%d bytes", n)
}

// SizeText is a byte count for people ("1.5 MiB").
func SizeText(n int64) string { return sizeText(n) }
