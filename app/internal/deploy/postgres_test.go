package deploy

import (
	"bytes"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"copperforge/internal/compose"
	"copperforge/internal/nodeproto"
)

// fakeDBDocker emulates the docker commands of the database scripts, with
// state in files under $FAKE_STATE: "volume" (the volume exists),
// "network", "running" (the database container runs; it holds the image
// ID). pg_dump prints a fixed dump, or fails with FAKE_DUMP_FAIL.
const fakeDBDocker = `#!/bin/sh
echo "docker $*" >> "$FAKE_CALLS"
st="$FAKE_STATE"
case "$1" in
  volume) [ -e "$st/volume" ]; exit $? ;;
  network)
    case "$2" in
      inspect) [ -e "$st/network" ]; exit $? ;;
      create) touch "$st/network" ;;
      rm) rm -f "$st/network" ;;
    esac
    exit 0 ;;
  image)
    if [ "$2" = inspect ] && [ "$3" = -f ]; then echo sha256:img; fi
    exit 0 ;;
  container)
    [ -e "$st/running" ] || exit 1
    if [ "$3" = -f ]; then
      case "$4" in
        *Image*) echo "$(cat "$st/running") true" ;;
        *) echo true ;;
      esac
    fi
    exit 0 ;;
  rm)
    for a in "$@"; do case "$a" in copperforge_db-*) rm -f "$st/running" ;; esac; done
    exit 0 ;;
  run)
    for a in "$@"; do case "$a" in postgres:*) echo sha256:img > "$st/running"; touch "$st/volume" ;; esac; done
    exit 0 ;;
  exec)
    case "$*" in
      *pg_isready*) exit 0 ;;
      *pg_dump*)
        if [ -n "$FAKE_DUMP_FAIL" ]; then echo "pg_dump: error: connection refused" >&2; exit 1; fi
        printf 'PGDMP fake dump \001\002\003 of the app\n'
        exit 0 ;;
    esac ;;
  compose)
    case "$*" in *" up "*) if [ -e "$st/fail-up" ]; then echo "compose: bad file" >&2; exit 1; fi ;; esac ;;
esac
exit 0
`

// dbNode is a fake node for the database scripts: coppersmith's home,
// docker's state, and the app directory ~/apps/coolpw.
type dbNode struct {
	home, state, app string
}

func newDBNode(t *testing.T) *dbNode {
	t.Helper()
	root := t.TempDir()
	n := &dbNode{home: filepath.Join(root, "home"), state: filepath.Join(root, "docker")}
	n.app = filepath.Join(n.home, "apps", "coolpw")
	for _, d := range []string{n.app, n.state} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.WriteFile(filepath.Join(n.app, "Dockerfile"), []byte("FROM scratch\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	files, err := compose.Compile(compose.FromLegacy("container", 3000, 80, 0, true, 18), "coolpw")
	if err != nil {
		t.Fatal(err)
	}
	if err := os.MkdirAll(filepath.Join(n.app, compose.Dir), 0o755); err != nil {
		t.Fatal(err)
	}
	for path, body := range files.Map() {
		if err := os.WriteFile(filepath.Join(n.app, path), []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return n
}

// run runs a script as the agent does (sh -e -s -- args) in dir against
// fake docker and ss; it returns the output, the docker calls and the exit
// code. COPPERFORGE_SH picks the shell (for example dash), as in
// runScript.
func (n *dbNode) run(t *testing.T, script, dir string, args []string, env ...string) (out, calls string, code int) {
	t.Helper()
	shell := os.Getenv("COPPERFORGE_SH")
	if shell == "" {
		shell = "sh"
	}
	sh, err := exec.LookPath(shell)
	if err != nil {
		t.Skip("no " + shell)
	}
	bin := t.TempDir()
	log := filepath.Join(bin, "calls.log")
	for name, body := range map[string]string{"docker": fakeDBDocker, "ss": "#!/bin/sh\nexit 0\n", "sleep": "#!/bin/sh\nexit 0\n"} {
		if err := os.WriteFile(filepath.Join(bin, name), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	cmd := exec.Command(sh, append([]string{"-e", "-s", "--"}, args...)...)
	cmd.Dir = dir
	cmd.Env = append([]string{"PATH=" + bin + ":/usr/bin:/bin", "HOME=" + n.home, "FAKE_STATE=" + n.state, "FAKE_CALLS=" + log, "COPPERFORGE_ENV=prod"}, env...)
	cmd.Stdin = strings.NewReader(script + "\n")
	b, err := cmd.CombinedOutput()
	if ee, ok := err.(*exec.ExitError); ok {
		code = ee.ExitCode()
	} else if err != nil {
		t.Fatal(err)
	}
	c, _ := os.ReadFile(log)
	return string(b), string(c), code
}

func (n *dbNode) file(name string) string {
	b, _ := os.ReadFile(filepath.Join(n.home, "postgres", "coolpw", name))
	return string(b)
}

func (n *dbNode) mode(t *testing.T, name string) os.FileMode {
	t.Helper()
	fi, err := os.Stat(filepath.Join(n.home, "postgres", "coolpw", name))
	if err != nil {
		t.Fatal(err)
	}
	return fi.Mode().Perm()
}

// TestPostgresVersions covers the fixed list: the default is offered,
// only listed majors are valid, and images are the official ones.
func TestPostgresVersions(t *testing.T) {
	if NewestPostgres() != PostgresVersions[len(PostgresVersions)-1] || !ValidPostgresMajor(NewestPostgres()) {
		t.Fatal("the newest version is the last one offered")
	}
	if !ValidPostgresMajor(DefaultPostgres) {
		t.Fatal("the default version is not offered")
	}
	for _, v := range []int{0, -1, 15, 99} {
		if ValidPostgresMajor(v) {
			t.Errorf("%d is valid", v)
		}
	}
	for i := 1; i < len(PostgresVersions); i++ {
		if PostgresVersions[i] <= PostgresVersions[i-1] {
			t.Fatal("PostgresVersions must be ascending")
		}
	}
	if PostgresImage(18) != "postgres:18" || DBResource("shop") != "copperforge_db-shop" || DBState("shop") != "postgres/shop" {
		t.Fatal("names")
	}
	// The database's names never collide with the app's own containers,
	// images and volumes, which all start with "copperforge-".
	if strings.HasPrefix(DBResource("x"), "copperforge-") {
		t.Fatal("database names collide with app names")
	}
}

// TestDBScriptsStatic checks the database scripts are valid sh, fit an app
// exec, carry no root step and interpolate no setting: the version is the
// only input, as the validated COPPERFORGE_DB_MAJOR.
func TestDBScriptsStatic(t *testing.T) {
	sh, err := exec.LookPath("sh")
	if err != nil {
		t.Skip("no sh")
	}
	for name, s := range map[string]string{"compose": NodeComposeCommand, "backup": DBBackupScript, "dump": DBDumpScript} {
		c := exec.Command(sh, "-n")
		c.Stdin = strings.NewReader(s + "\n")
		if out, err := c.CombinedOutput(); err != nil {
			t.Errorf("%s: sh -n: %v %s", name, err, out)
		}
		if len(s) > nodeproto.MaxScript {
			t.Errorf("%s: %d bytes, more than an app exec takes", name, len(s))
		}
		for _, bad := range []string{"sudo ", "systemctl", "apt-get", "ufw", "iptables", "/tmp"} {
			if strings.Contains(s, bad) && (name == "backup" || name == "dump" || strings.Contains(dbPrelude(), bad)) {
				t.Errorf("%s contains %q", name, bad)
			}
		}
	}
	// The database container publishes no port.
	run := regexp.MustCompile(`docker run -d --name "\$db"[^\n]*(\\\n[^\n]*)*`).FindString(NodeComposeCommand)
	if run == "" || strings.Contains(run, " -p ") || strings.Contains(run, "--publish") || !strings.Contains(run, `--network "$db"`) {
		t.Fatalf("database run: %q", run)
	}
	for _, s := range []string{DBBackupScript, DBDumpScript} {
		req := nodeproto.AppExec{ID: "dbtest-12345", Script: s, Args: []string{"coolpw", "predeploy"}, Timeout: DBBackupTimeout}
		if err := req.Validate(); err != nil {
			t.Fatalf("app exec: %v", err)
		}
	}
	env := nodeproto.AppExec{ID: "dbtest-12345", Script: NodeComposeCommand, Dir: "coolpw", Env: []string{"COPPERFORGE_DB_MAJOR=18"}, Timeout: NodeTimeout}
	if err := env.Validate(); err != nil {
		t.Fatalf("deploy exec: %v", err)
	}
}

// TestNodeContainerDatabase runs the container script with the managed
// database against fake docker: the password made on the node (never in
// a command line or the output), the database checked before the build
// and started before the old app stops, without a published port, the
// app on its network with the database variables winning over .env, the
// second deployment reusing the running database, PostgreSQL 16's data
// directory, and turning it off (container and network removed, data
// kept).
func TestNodeContainerDatabase(t *testing.T) {
	n := newDBNode(t)
	if err := os.WriteFile(filepath.Join(n.app, ".env"), []byte("SECRET=1\nDATABASE_URL=sqlite:///data/app.db\n  PGHOST = elsewhere\nPGHOSTADDR=1.2.3.4\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	out, calls, code := n.run(t, NodeComposeCommand, n.app, nil, "COPPERFORGE_DB_MAJOR=19", "COPPERFORGE_PORTS=80/tcp")
	if code != 0 {
		t.Fatalf("exit %d: %s\n%s", code, out, calls)
	}
	pw := n.file("password")
	if !regexp.MustCompile(`^[0-9a-f]{64}$`).MatchString(pw) || n.mode(t, "password") != 0o600 || n.mode(t, "db.env") != 0o600 || n.mode(t, "app.env") != 0o600 || n.mode(t, ".") != 0o700 || n.mode(t, "dumps") != 0o700 {
		t.Fatalf("password %q or modes", pw)
	}
	if strings.Contains(out, pw) || strings.Contains(calls, pw) {
		t.Fatal("the password reached the output or a command line")
	}
	if n.file("major") != "19\n" || !strings.Contains(n.file("db.env"), "POSTGRES_PASSWORD="+pw+"\n") {
		t.Fatalf("marker %q, db.env", n.file("major"))
	}
	appEnv := n.file("app.env")
	for _, want := range []string{"SECRET=1\n", "PGHOSTADDR=1.2.3.4\n", "DATABASE_URL=postgres://app:" + pw + "@db:5432/app?sslmode=disable\n", "PGHOST=db\n", "PGPORT=5432\n", "PGUSER=app\n", "PGPASSWORD=" + pw + "\n", "PGDATABASE=app\n"} {
		if !strings.Contains(appEnv, want) {
			t.Errorf("app.env lacks %q", want)
		}
	}
	if strings.Contains(appEnv, "sqlite") || strings.Contains(appEnv, "elsewhere") {
		t.Errorf("app.env kept .env's database variables: %q", appEnv)
	}
	state := filepath.Join(n.home, "postgres", "coolpw")
	dbRun := "docker run -d --name copperforge_db-coolpw --restart unless-stopped --network copperforge_db-coolpw --network-alias db --env-file " + state + "/db.env -v copperforge_db-coolpw:/var/lib/postgresql postgres:19"
	appRun := " up -d --remove-orphans"
	order := []string{" config -q", "docker volume inspect copperforge_db-coolpw", ".yaml build", "docker network create copperforge_db-coolpw", "docker pull -q postgres:19",
		dbRun, "docker exec copperforge_db-coolpw pg_isready", "docker container inspect copperforge-static-coolpw", appRun}
	at := 0
	for _, want := range order {
		i := strings.Index(calls[at:], want)
		if i < 0 {
			t.Fatalf("missing or out of order: %q\n%s", want, calls)
		}
		at += i + len(want)
	}
	if strings.Contains(calls, "docker volume rm") || !strings.Contains(out, "reach PostgreSQL 19 at db:5432") {
		t.Fatalf("calls:\n%s\noutput:\n%s", calls, out)
	}

	// The second deployment finds it running on the same image.
	out, calls, code = n.run(t, NodeComposeCommand, n.app, nil, "COPPERFORGE_DB_MAJOR=19")
	if code != 0 || strings.Contains(calls, "--name copperforge_db-coolpw") || !strings.Contains(out, "PostgreSQL 19 is running as copperforge_db-coolpw") || n.file("password") != pw {
		t.Fatalf("redeploy: exit %d %s\n%s", code, out, calls)
	}

	// Turned off: the container and network go, the data stays.
	out, calls, code = n.run(t, NodeComposeCommand, n.app, nil)
	if code != 0 || !strings.Contains(calls, "docker rm -f copperforge_db-coolpw") || !strings.Contains(calls, "docker network rm copperforge_db-coolpw") ||
		strings.Contains(calls, "volume rm") || !strings.Contains(calls, " up -d --remove-orphans") ||
		strings.Contains(calls, "docker run") || !strings.Contains(out, "The managed database is off") || n.file("password") != pw {
		t.Fatalf("off: exit %d %s\n%s", code, out, calls)
	}
	if _, err := os.Stat(filepath.Join(n.state, "volume")); err != nil {
		t.Fatal("the volume is gone")
	}
	// On again: the same data and password.
	if out, calls, code = n.run(t, NodeComposeCommand, n.app, nil, "COPPERFORGE_DB_MAJOR=19"); code != 0 || n.file("password") != pw || !strings.Contains(calls, dbRun) {
		t.Fatalf("on again: exit %d %s\n%s", code, out, calls)
	}

	// PostgreSQL before 18 keeps its data in the data subdirectory.
	m := newDBNode(t)
	if out, calls, code := m.run(t, NodeComposeCommand, m.app, nil, "COPPERFORGE_DB_MAJOR=16"); code != 0 ||
		!strings.Contains(calls, "-v copperforge_db-coolpw:/var/lib/postgresql/data postgres:16") {
		t.Fatalf("16: exit %d %s\n%s", code, out, calls)
	}

	// A template without the database stops one left from before.
	if out, calls, code := m.run(t, NodeComposeCommand, m.app, nil); code != 0 || !strings.Contains(calls, "docker rm -f copperforge_db-coolpw") {
		t.Fatalf("without the database: exit %d %s\n%s", code, out, calls)
	}
}

// TestNodeContainerDatabaseRefusals covers what stops a deployment before
// anything changes (no build, no container removed): a version that is
// not offered, a database holding another major version's data, and a
// volume without its version marker or password.
func TestNodeContainerDatabaseRefusals(t *testing.T) {
	n := newDBNode(t)
	untouched := func(name, out, calls string, code int, want string) {
		t.Helper()
		if code == 0 || !strings.Contains(out, want) || strings.Contains(calls, " build") || strings.Contains(calls, "docker rm") || strings.Contains(calls, "docker run") || strings.Contains(calls, " up -d") {
			t.Fatalf("%s: exit %d\n%s\n%s", name, code, out, calls)
		}
	}
	out, calls, code := n.run(t, NodeComposeCommand, n.app, nil, "COPPERFORGE_DB_MAJOR=15")
	untouched("not offered", out, calls, code, "PostgreSQL 15 is not offered")

	if out, calls, code := n.run(t, NodeComposeCommand, n.app, nil, "COPPERFORGE_DB_MAJOR=18"); code != 0 {
		t.Fatalf("first: exit %d %s\n%s", code, out, calls)
	}
	out, calls, code = n.run(t, NodeComposeCommand, n.app, nil, "COPPERFORGE_DB_MAJOR=19")
	untouched("version change", out, calls, code, "holds PostgreSQL 18 data (volume copperforge_db-coolpw), and this deployment asks for PostgreSQL 19")
	if !strings.Contains(out, "Nothing was changed") || n.file("major") != "18\n" {
		t.Fatalf("version change: %s", out)
	}
	out, calls, code = n.run(t, NodeComposeCommand, n.app, nil, "COPPERFORGE_DB_MAJOR=17")
	untouched("downgrade", out, calls, code, "Copperforge never upgrades or downgrades a database")

	if err := os.Remove(filepath.Join(n.home, "postgres", "coolpw", "password")); err != nil {
		t.Fatal(err)
	}
	out, calls, code = n.run(t, NodeComposeCommand, n.app, nil, "COPPERFORGE_DB_MAJOR=18")
	untouched("password missing", out, calls, code, "its password file ~/postgres/coolpw/password is missing")

	if err := os.Remove(filepath.Join(n.home, "postgres", "coolpw", "major")); err != nil {
		t.Fatal(err)
	}
	out, calls, code = n.run(t, NodeComposeCommand, n.app, nil, "COPPERFORGE_DB_MAJOR=18")
	untouched("marker missing", out, calls, code, "~/postgres/coolpw/major, which records the PostgreSQL version")
}

// TestDBBackupScript runs the backup script against fake docker: no
// database (exit DBNoDatabase), a saved dump with older ones pruned per
// kind, a failed pg_dump (nothing saved), and invalid arguments.
func TestDBBackupScript(t *testing.T) {
	n := newDBNode(t)
	out, calls, code := n.run(t, DBBackupScript, n.home, []string{"coolpw", "predeploy"})
	if code != DBNoDatabase || !strings.Contains(out, "No database runs") || strings.Contains(calls, "pg_dump") {
		t.Fatalf("no database: exit %d %s", code, out)
	}
	if _, _, code := n.run(t, NodeComposeCommand, n.app, nil, "COPPERFORGE_DB_MAJOR=19"); code != 0 {
		t.Fatal("deploy")
	}
	dumps := filepath.Join(n.home, "postgres", "coolpw", "dumps")
	for i := range PreDeployKeep + 2 {
		_ = os.WriteFile(filepath.Join(dumps, fmt.Sprintf("predeploy-2020010%dT000000Z.dump", i+1)), []byte("old"), 0o600)
	}
	_ = os.WriteFile(filepath.Join(dumps, "nightly-20200101T000000Z.dump"), []byte("old"), 0o600)
	_ = os.WriteFile(filepath.Join(dumps, "notes.txt"), []byte("mine"), 0o600)
	out, calls, code = n.run(t, DBBackupScript, n.home, []string{"coolpw", "predeploy"})
	if code != 0 || !regexp.MustCompile(`Saved ~/postgres/coolpw/dumps/predeploy-\d{8}T\d{6}Z\.dump \(\d+ bytes\)`).MatchString(out) ||
		!strings.Contains(calls, `docker exec copperforge_db-coolpw sh -c PGPASSWORD="$POSTGRES_PASSWORD" exec pg_dump -U app -d app -Fc`) {
		t.Fatalf("backup: exit %d %s\n%s", code, out, calls)
	}
	entries, _ := os.ReadDir(dumps)
	var pre, other []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "predeploy-") {
			pre = append(pre, e.Name())
		} else {
			other = append(other, e.Name())
		}
	}
	if len(pre) != PreDeployKeep || pre[0] != "predeploy-20200104T000000Z.dump" || len(other) != 2 || strings.Count(out, "Removed the older backup") != 3 {
		t.Fatalf("kept %v and %v; %s", pre, other, out)
	}
	newest, _ := os.ReadFile(filepath.Join(dumps, pre[len(pre)-1]))
	if !strings.HasPrefix(string(newest), "PGDMP fake dump") {
		t.Fatalf("dump %q", newest)
	}
	out, _, code = n.run(t, DBBackupScript, n.home, []string{"coolpw", "nightly"}, "FAKE_DUMP_FAIL=1")
	if code != 1 || !strings.Contains(out, "pg_dump failed: no backup was saved") {
		t.Fatalf("failed dump: exit %d %s", code, out)
	}
	entries, _ = os.ReadDir(dumps)
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") || e.Name() != "nightly-20200101T000000Z.dump" && strings.HasPrefix(e.Name(), "nightly-") {
			t.Fatalf("a failed dump left %s", e.Name())
		}
	}
	for _, args := range [][]string{{"../x", "nightly"}, {"", "nightly"}, {"Coolpw", "nightly"}, {"coolpw", "weekly"}} {
		if out, _, code := n.run(t, DBBackupScript, n.home, args); code != 1 || !strings.Contains(out, "invalid") {
			t.Errorf("%v: exit %d %s", args, code, out)
		}
	}
}

// TestDBDumpScript runs the download script against fake docker and
// decodes its output with DumpReceiver, as Copperforge does.
func TestDBDumpScript(t *testing.T) {
	n := newDBNode(t)
	if _, _, code := n.run(t, NodeComposeCommand, n.app, nil, "COPPERFORGE_DB_MAJOR=19"); code != 0 {
		t.Fatal("deploy")
	}
	out, _, code := n.run(t, DBDumpScript, n.home, []string{"coolpw"})
	if code != 0 {
		t.Fatalf("exit %d %s", code, out)
	}
	var got bytes.Buffer
	r := &DumpReceiver{W: &got, Max: MaxDumpBytes}
	for i := 0; i < len(out); i += 7 { // in odd pieces
		_, _ = r.Write([]byte(out[i:min(i+7, len(out))]))
	}
	size, err := r.Finish()
	if err != nil || size != int64(got.Len()) || !strings.HasPrefix(got.String(), "PGDMP fake dump \x01\x02\x03") {
		t.Fatalf("received %d %v %q", size, err, got.String())
	}
	entries, _ := os.ReadDir(filepath.Join(n.home, "postgres", "coolpw", "dumps"))
	if len(entries) != 0 {
		t.Fatalf("the download's file stayed: %v", entries)
	}
	out, _, code = n.run(t, DBDumpScript, n.home, []string{"coolpw"}, "FAKE_DUMP_FAIL=1")
	if code != 1 || strings.Contains(out, "DUMP ") || !strings.Contains(out, "pg_dump failed") {
		t.Fatalf("failed dump: exit %d %s", code, out)
	}
}

// dumpOutput frames data as DBDumpScript does.
func dumpOutput(data []byte) string {
	sum := sha256.Sum256(data)
	var b strings.Builder
	fmt.Fprintf(&b, "DUMP %d %s\n", len(data), hex.EncodeToString(sum[:]))
	enc := base64.StdEncoding.EncodeToString(data)
	for len(enc) > 0 {
		n := min(76, len(enc))
		b.WriteString("D:" + enc[:n] + "\n")
		enc = enc[n:]
	}
	b.WriteString("END\n")
	return b.String()
}

// TestDumpReceiver covers decoding a dump in arbitrary pieces, the size
// cap (which stops the transfer), and every way a transfer can be broken.
func TestDumpReceiver(t *testing.T) {
	data := bytes.Repeat([]byte("dump\x00\xff"), 1000)
	recv := func(out string, max int64) (*DumpReceiver, *bytes.Buffer, int) {
		var buf bytes.Buffer
		stops := 0
		r := &DumpReceiver{W: &buf, Max: max, Stop: func() { stops++ }}
		for i := 0; i < len(out); i += 333 {
			_, _ = r.Write([]byte(out[i:min(i+333, len(out))]))
		}
		return r, &buf, stops
	}
	r, buf, stops := recv("making it\n"+dumpOutput(data), MaxDumpBytes)
	if n, err := r.Finish(); err != nil || n != int64(len(data)) || !bytes.Equal(buf.Bytes(), data) || stops != 0 || r.Messages() != "making it" {
		t.Fatalf("ok: %d %v stops=%d %q", n, err, stops, r.Messages())
	}
	r, _, stops = recv(dumpOutput(data), 100)
	if _, err := r.Finish(); err == nil || !strings.Contains(err.Error(), "more than the 100 bytes Copperforge accepts") || stops != 1 {
		t.Fatalf("cap: %v stops=%d", err, stops)
	}
	good := dumpOutput(data)
	lines := strings.Split(strings.TrimSuffix(good, "\n"), "\n")
	for name, out := range map[string]string{
		"nothing":    "pg_dump failed.\n",
		"cut off":    strings.Join(lines[:len(lines)-2], "\n") + "\n",
		"no end":     strings.Join(lines[:len(lines)-1], "\n") + "\n",
		"short":      strings.Replace(good, "DUMP 6000", "DUMP 6001", 1),
		"long":       strings.Replace(good, "DUMP 6000", "DUMP 5000", 1),
		"checksum":   strings.Replace(good, lines[0][len(lines[0])-4:], "0000", 1),
		"base64":     strings.Replace(good, "D:"+lines[1][2:6], "D:!!!!", 1),
		"data first": "D:AAAA\n" + good,
		"bad header": "DUMP x y\n",
		"after end":  good + "D:AAAA\n",
		"overlong":   "DUMP 1 " + strings.Repeat("0", 64) + "\n" + "D:" + strings.Repeat("A", maxDumpLine+10),
		"half group": "DUMP 1 " + strings.Repeat("0", 64) + "\nD:AA\nEND\n",
	} {
		r, _, _ := recv(out, MaxDumpBytes)
		if _, err := r.Finish(); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

// TestScrubDatabasePasswords covers Scrub hiding database passwords by
// shape (Copperforge never knows them).
func TestScrubDatabasePasswords(t *testing.T) {
	in := "url postgres://app:0123abcd@db:5432/app?sslmode=disable and postgresql://u:p%40ss@h/x\nPGPASSWORD=deadbeef\nPOSTGRES_PASSWORD: s3cret more\npostgres://app@db/app\n" + // pragma: allowlist secret
		"SQLALCHEMY postgresql+asyncpg://app:asyncpw1@db/app\nexport PGPASSWORD='quoted1' next\n{\"PGPASSWORD\":\"json1\",\"x\":1}" // pragma: allowlist secret
	got := Scrub(in)
	for _, leak := range []string{"0123abcd", "p%40ss", "deadbeef", "s3cret", "asyncpw1", "quoted1", "json1"} {
		if strings.Contains(got, leak) {
			t.Errorf("%q left in %q", leak, got)
		}
	}
	for _, keep := range []string{"postgres://app:[secret]@db:5432/app", "PGPASSWORD=[secret]", "POSTGRES_PASSWORD: [secret] more", "postgres://app@db/app",
		"postgresql+asyncpg://app:[secret]@db/app", "PGPASSWORD='[secret]' next", `"PGPASSWORD":"[secret]","x":1`} {
		if !strings.Contains(got, keep) {
			t.Errorf("%q missing from %q", keep, got)
		}
	}
	if Scrub("plain text") != "plain text" {
		t.Fatal("changed plain text")
	}
}
