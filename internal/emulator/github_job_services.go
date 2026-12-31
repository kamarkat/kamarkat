package emulator

import (
	"context"
	"fmt"
	"net"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"
)

// ghJobService is one of a job's service containers (jobs.<job>.services.<name>), as GitHub Actions runs them beside
// the job: here a postgres image is run from the emulator's own PostgreSQL binaries, on the host port the job maps,
// for the job's life. A job's steps reach it at 127.0.0.1:<host port> exactly as they reach a runner's container.
type ghJobService struct {
	Image   string            `yaml:"image"`
	Env     map[string]string `yaml:"env"`
	Ports   []string          `yaml:"ports"`
	Options string            `yaml:"options"`
}

// servicePorts serializes jobs that map the same host port: a second job waits for the first one's service to end.
var servicePorts sync.Map // int -> *sync.Mutex

// startJobServices starts a job's services and returns what stops them. A service the emulator cannot run (an image
// other than postgres, a container port other than 5432, a host port another process holds) fails the job, naming
// why, rather than letting its steps find nothing listening.
func (g *GitHubServer) startJobServices(ctx context.Context, metaDir string, services map[string]ghJobService, log *strings.Builder) (func(), error) {
	var stops []func()
	stopAll := func() {
		for i := len(stops) - 1; i >= 0; i-- {
			stops[i]()
		}
	}
	for name, svc := range services {
		stop, err := g.startPostgresService(ctx, metaDir, name, svc, log)
		if err != nil {
			stopAll()
			return nil, fmt.Errorf("service %q: %w", name, err)
		}
		stops = append(stops, stop)
	}
	return stopAll, nil
}

func (g *GitHubServer) startPostgresService(ctx context.Context, metaDir, name string, svc ghJobService, log *strings.Builder) (func(), error) {
	if !strings.HasPrefix(svc.Image, "postgres:") && svc.Image != "postgres" {
		return nil, fmt.Errorf("image %q: the emulator runs a job's postgres service only", svc.Image)
	}
	if len(svc.Ports) != 1 {
		return nil, fmt.Errorf("needs exactly one port mapping (host:5432), got %v", svc.Ports)
	}
	hostSide, containerSide, ok := strings.Cut(svc.Ports[0], ":")
	if !ok || containerSide != "5432" {
		return nil, fmt.Errorf("port mapping %q: expected <host port>:5432", svc.Ports[0])
	}
	port, err := strconv.Atoi(hostSide)
	if err != nil || port <= 0 || port > 65535 {
		return nil, fmt.Errorf("port mapping %q: host port is not a port", svc.Ports[0])
	}
	lockAny, _ := servicePorts.LoadOrStore(port, &sync.Mutex{})
	lock := lockAny.(*sync.Mutex)
	lock.Lock()
	if ln, lErr := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", port)); lErr != nil {
		lock.Unlock()
		return nil, fmt.Errorf("host port %d is held by another process: %w", port, lErr)
	} else {
		_ = ln.Close()
	}
	pgRoot, err := ResolveCachedPostgresDir(g.pgConfig)
	if err != nil {
		lock.Unlock()
		return nil, fmt.Errorf("the emulator's PostgreSQL binaries: %w", err)
	}
	user := svc.Env["POSTGRES_USER"]
	if user == "" {
		user = "postgres" // the postgres image's own default superuser
	}
	db := svc.Env["POSTGRES_DB"]
	if db == "" {
		db = user // the postgres image creates a database named for its user
	}
	dataDir := filepath.Join(metaDir, "svc-"+name)
	initCmd := exec.CommandContext(ctx, filepath.Join(pgRoot, "bin", "initdb"), "-D", dataDir, "-U", user, "--auth=trust", "--encoding=UTF8", "--no-sync")
	initCmd.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
	if out, iErr := initCmd.CombinedOutput(); iErr != nil {
		lock.Unlock()
		return nil, fmt.Errorf("initdb: %w\n%s", iErr, strings.TrimSpace(string(out)))
	}
	// TCP only: the job's steps connect to 127.0.0.1:<port>, and a socket under the job's folder would exceed the
	// platform's socket path limit.
	pg := exec.Command(filepath.Join(pgRoot, "bin", "postgres"), "-D", dataDir, "-p", strconv.Itoa(port),
		"-c", "listen_addresses=127.0.0.1", "-c", "unix_socket_directories=", "-c", "fsync=off")
	pg.Env = append(os.Environ(), "LC_ALL=C", "TZ=UTC")
	pg.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	var pgLog strings.Builder
	pg.Stdout, pg.Stderr = &pgLog, &pgLog
	if sErr := pg.Start(); sErr != nil {
		lock.Unlock()
		return nil, fmt.Errorf("starting postgres: %w", sErr)
	}
	stop := func() {
		_ = syscall.Kill(-pg.Process.Pid, syscall.SIGINT)
		done := make(chan struct{})
		go func() { _ = pg.Wait(); close(done) }()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			_ = syscall.Kill(-pg.Process.Pid, syscall.SIGKILL)
			<-done
		}
		_ = os.RemoveAll(dataDir)
		lock.Unlock()
	}
	// The emulator's PostgreSQL bundle holds the server alone (initdb, pg_ctl, postgres): readiness and the image's
	// database are checked and made over the wire, as the emulator's own databases are (postgres.go).
	adminURL := fmt.Sprintf("postgres://%s@127.0.0.1:%d/postgres?sslmode=disable", user, port)
	if pErr := pingPostgresURL(ctx, adminURL, 30*time.Second); pErr != nil {
		stop()
		return nil, fmt.Errorf("postgres did not become ready on port %d: %w\n%s", port, pErr, strings.TrimSpace(pgLog.String()))
	}
	if db != "postgres" {
		if cErr := execPostgresSQL(ctx, adminURL, fmt.Sprintf(`CREATE DATABASE %s`, quotePGIdent(db))); cErr != nil {
			stop()
			return nil, fmt.Errorf("creating database %q: %w", db, cErr)
		}
	}
	fmt.Fprintf(log, "service %q: postgres listening on 127.0.0.1:%d (user %s, database %s)\n", name, port, user, db)
	return stop, nil
}
