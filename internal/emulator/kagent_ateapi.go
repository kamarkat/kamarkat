package emulator

import (
	"bufio"
	"context"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"crypto/subtle"
	"crypto/tls"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"sort"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	ateapipb "github.com/kamarkat/kamarkat/internal/emulator/ateapipb"
	"golang.org/x/net/http2"
	"golang.org/x/net/http2/h2c"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/credentials"
	"google.golang.org/grpc/credentials/insecure"
	"google.golang.org/grpc/encoding"
	"google.golang.org/grpc/metadata"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/encoding/protojson"
	"google.golang.org/protobuf/types/known/timestamppb"
	authenticationv1 "k8s.io/api/authentication/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/apis/meta/v1/unstructured"
	"k8s.io/apimachinery/pkg/runtime/schema"
	"k8s.io/client-go/kubernetes"
	"sigs.k8s.io/controller-runtime/pkg/client"
)

const kagentGRPCMaxMessageBytes = 16 << 20

// rawBytesCodec forwards opaque gRPC payloads in atenet-router without protobuf decoding.
type rawBytesCodec struct{}

func (rawBytesCodec) Marshal(v any) ([]byte, error) {
	b, ok := v.([]byte)
	if !ok {
		return nil, fmt.Errorf("expected []byte, got %T", v)
	}
	return b, nil
}

func (rawBytesCodec) Unmarshal(data []byte, v any) error {
	ptr, ok := v.(*[]byte)
	if !ok {
		return fmt.Errorf("expected *[]byte, got %T", v)
	}
	*ptr = append((*ptr)[:0], data...)
	return nil
}

func (rawBytesCodec) Name() string { return "raw" }

func init() {
	encoding.RegisterCodec(rawBytesCodec{})
}

type ateAtespaceRecord struct {
	Res *ateapipb.Atespace
}

type ateTemplateRecord struct {
	Proto *ateapipb.ActorTemplate
}

type ateTagRecord struct {
	Proto      *ateapipb.Tag
	SnapshotID string
	DataDir    string
}

type ateSnapshotRecord struct {
	ID         string
	Generation int64
	URI        string
	DataDir    string
	Fidelity   ateapipb.SnapshotFidelity
	Owner      ateapipb.SnapshotOwner
	CreateTime time.Time
}

type actorProcHandle struct {
	cmd        *exec.Cmd
	pgid       int
	grpcPort   int
	readyzPort int
	httpPort   int
	// rootfs is the Actor's root: its private ports are recorded under run/kakt/ports (actor_shim.go).
	rootfs       string
	ctrlProxySrv *http.Server
	egressSrv    *http.Server
	logs         *podLogSink
	done         chan struct{}
}

// hostPort is where a port of the Actor is served on the host: the substrate's own ports (80, 8080, 8081) on the
// ports kakt assigned, any other port on the one its listener was given in the Actor's private port space, as a
// pod's network namespace serves every port it listens on. A port nothing listens on is an error naming it.
func (p *actorProcHandle) hostPort(port int) (int, error) {
	switch port {
	case 80:
		return p.grpcPort, nil
	case 8080:
		return p.httpPort, nil
	case 8081:
		return p.readyzPort, nil
	}
	if port <= 0 || port > 65535 {
		return 0, fmt.Errorf("port %d is not a TCP port", port)
	}
	raw, err := os.ReadFile(filepath.Join(p.rootfs, "run", "kakt", "ports", strconv.Itoa(port)))
	if errors.Is(err, os.ErrNotExist) {
		return 0, fmt.Errorf("nothing in the Actor listens on port %d", port)
	}
	if err != nil {
		return 0, fmt.Errorf("reading the Actor's port %d: %w", port, err)
	}
	real, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil || real <= 0 || real > 65535 {
		return 0, fmt.Errorf("the Actor's port %d record %q is not a port", port, strings.TrimSpace(string(raw)))
	}
	return real, nil
}

func (p *actorProcHandle) running() bool {
	if p == nil || p.cmd == nil || p.cmd.Process == nil {
		return false
	}
	select {
	case <-p.done:
		return false
	default:
	}
	if p.cmd.ProcessState != nil && p.cmd.ProcessState.Exited() {
		return false
	}
	return syscall.Kill(p.cmd.Process.Pid, 0) == nil
}

func (p *actorProcHandle) stop() {
	if p == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if p.ctrlProxySrv != nil {
		_ = p.ctrlProxySrv.Shutdown(ctx)
	}
	if p.egressSrv != nil {
		_ = p.egressSrv.Shutdown(ctx)
	}
	if p.cmd == nil || p.cmd.Process == nil {
		return
	}
	pid := p.cmd.Process.Pid
	// Every process of the Actor ends with it, as a pod's or a micro-VM's does: also those its processes started in
	// process groups of their own (a dev server, a database). Found before any is signalled, while each still has its
	// parent.
	groups := unionGroups(actorProcessGroups(pid), actorMemberGroups(p.rootfs))
	signalGroups(groups, syscall.SIGTERM)
	select {
	case <-p.done:
	case <-time.After(4 * time.Second):
		signalGroups(groups, syscall.SIGKILL)
		<-p.done
	}
	// A group that outlived the Actor's root is ended now, with any its processes started while it stopped.
	signalGroups(unionGroups(groups, actorMemberGroups(p.rootfs)), syscall.SIGKILL)
}

// unionGroups is a and b without repeats.
func unionGroups(a, b []int) []int {
	seen := map[int]bool{}
	var out []int
	for _, g := range append(append([]int{}, a...), b...) {
		if !seen[g] {
			seen[g] = true
			out = append(out, g)
		}
	}
	return out
}

// actorProcessGroups is the process group of root and of every process descending from it.
func actorProcessGroups(root int) []int {
	out, err := exec.Command("ps", "-A", "-o", "pid=,ppid=,pgid=").Output()
	if err != nil {
		return []int{root}
	}
	children := map[int][]int{}
	pgidOf := map[int]int{}
	for _, line := range strings.Split(string(out), "\n") {
		f := strings.Fields(line)
		if len(f) != 3 {
			continue
		}
		pid, e1 := strconv.Atoi(f[0])
		ppid, e2 := strconv.Atoi(f[1])
		pgid, e3 := strconv.Atoi(f[2])
		if e1 != nil || e2 != nil || e3 != nil {
			continue
		}
		children[ppid] = append(children[ppid], pid)
		pgidOf[pid] = pgid
	}
	seen := map[int]bool{root: true}
	groups := []int{root}
	queue := []int{root}
	for len(queue) > 0 {
		next := queue[0]
		queue = queue[1:]
		for _, child := range children[next] {
			queue = append(queue, child)
			if g := pgidOf[child]; g > 1 && !seen[g] {
				seen[g] = true
				groups = append(groups, g)
			}
		}
	}
	return groups
}

func signalGroups(groups []int, sig syscall.Signal) {
	for _, g := range groups {
		_ = syscall.Kill(-g, sig)
	}
}

type ateActorRecord struct {
	Proto        *ateapipb.Actor
	EgressPolicy *ateapipb.EgressPolicy
	RootfsDir    string
	Snapshots    []ateSnapshotRecord
	NextSnapGen  int64
	Proc         *actorProcHandle
	S3Grant      *actorS3Grant
}

type bucketPrefix struct {
	Bucket string
	Prefix string
}

type actorS3Grant struct {
	AccessKeyID     string
	SecretAccessKey string
	SessionToken    string
	AuthToken       string
	AllowedPrefixes []bucketPrefix
}

type persistedAteActor struct {
	Proto        string              `json:"proto"`
	EgressPolicy string              `json:"egressPolicy,omitempty"`
	RootfsDir    string              `json:"rootfsDir"`
	NextSnapGen  int64               `json:"nextSnapGen"`
	Snapshots    []persistedSnapshot `json:"snapshots,omitempty"`
}

type persistedSnapshot struct {
	ID         string `json:"id"`
	Generation int64  `json:"generation"`
	URI        string `json:"uri"`
	DataDir    string `json:"dataDir"`
	CreateUnix int64  `json:"createUnix"`
}

// ateapiBridge serves substrate.ateapi.v1.Control + atenet-router on loopback for
// kagent-controller, supervising unmodified Actor processes under actorShimCSource.
type ateapiBridge struct {
	ateapipb.UnimplementedControlServer

	sup *KagentSupervisor

	mu         sync.Mutex
	lifecycle  map[string]chan struct{} // each Actor's lifecycle lock: one resume, suspend, revert or delete at a time
	atespaces  map[string]*ateAtespaceRecord
	templates  map[string]*ateTemplateRecord
	actors     map[string]*ateActorRecord
	actorLogs  map[string]*podLogSink
	tags       map[string]*ateTagRecord
	versionSeq int64
}

func newAteapiBridge(sup *KagentSupervisor) *ateapiBridge {
	b := &ateapiBridge{
		sup:       sup,
		atespaces: map[string]*ateAtespaceRecord{},
		templates: map[string]*ateTemplateRecord{},
		actors:    map[string]*ateActorRecord{},
		actorLogs: map[string]*podLogSink{},
		tags:      map[string]*ateTagRecord{},
	}
	_ = b.loadPersisted()
	return b
}

func (b *ateapiBridge) nextVersionLocked() int64 {
	b.versionSeq++
	return b.versionSeq
}

func newUID() string {
	var raw [16]byte
	_, _ = rand.Read(raw[:])
	raw[6] = (raw[6] & 0x0f) | 0x40
	raw[8] = (raw[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x", raw[0:4], raw[4:6], raw[6:8], raw[8:10], raw[10:16])
}

func keyNSName(atespace, name string) string { return atespace + "/" + name }

func (b *ateapiBridge) loadPersisted() error {
	base := b.statePath()
	for _, sub := range []string{"atespaces", "templates", "actors", "tags", "snapshots", "golden"} {
		if err := os.MkdirAll(filepath.Join(base, sub), 0o755); err != nil {
			return err
		}
	}
	if entries, err := os.ReadDir(filepath.Join(base, "atespaces")); err == nil {
		for _, e := range entries {
			if e.IsDir() || !strings.HasSuffix(e.Name(), ".json") {
				continue
			}
			if raw, rErr := os.ReadFile(filepath.Join(base, "atespaces", e.Name())); rErr == nil {
				var msg ateapipb.Atespace
				if protojson.Unmarshal(raw, &msg) == nil && msg.GetMetadata().GetName() != "" {
					b.atespaces[msg.GetMetadata().GetName()] = &ateAtespaceRecord{Res: &msg}
				}
			}
		}
	}
	_ = filepath.WalkDir(filepath.Join(base, "templates"), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".json") {
			return nil
		}
		if raw, rErr := os.ReadFile(p); rErr == nil {
			var msg ateapipb.ActorTemplate
			if protojson.Unmarshal(raw, &msg) == nil && msg.GetMetadata() != nil {
				b.templates[keyNSName(msg.GetMetadata().GetAtespace(), msg.GetMetadata().GetName())] = &ateTemplateRecord{Proto: &msg}
			}
		}
		return nil
	})
	_ = filepath.WalkDir(filepath.Join(base, "tags"), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(d.Name(), ".json") {
			return nil
		}
		if raw, rErr := os.ReadFile(p); rErr == nil {
			var wrap struct {
				Proto      string `json:"proto"`
				SnapshotID string `json:"snapshotId"`
				DataDir    string `json:"dataDir"`
			}
			if json.Unmarshal(raw, &wrap) == nil {
				var msg ateapipb.Tag
				if protojson.Unmarshal([]byte(wrap.Proto), &msg) == nil && msg.GetMetadata() != nil {
					b.tags[keyNSName(msg.GetMetadata().GetAtespace(), msg.GetMetadata().GetName())] = &ateTagRecord{
						Proto:      &msg,
						SnapshotID: wrap.SnapshotID,
						DataDir:    rebaseAteapiPath(base, wrap.DataDir),
					}
				}
			}
		}
		return nil
	})
	_ = filepath.WalkDir(filepath.Join(base, "actors"), func(p string, d os.DirEntry, err error) error {
		if err != nil || d.IsDir() || filepath.Base(p) != "actor.json" {
			return nil
		}
		if raw, rErr := os.ReadFile(p); rErr == nil {
			var pa persistedAteActor
			if json.Unmarshal(raw, &pa) != nil {
				return nil
			}
			var msg ateapipb.Actor
			if protojson.Unmarshal([]byte(pa.Proto), &msg) != nil || msg.GetMetadata() == nil {
				return nil
			}
			var pol *ateapipb.EgressPolicy
			if pa.EgressPolicy != "" {
				var pmsg ateapipb.EgressPolicy
				if protojson.Unmarshal([]byte(pa.EgressPolicy), &pmsg) == nil {
					pol = &pmsg
				}
			}
			// After an emulator restart, previously running processes are no longer alive.
			// Actors that were mid-turn (RUNNING) must surface ACTOR_STATE_CRASHED so kagent's
			// session crash recovery fails the interrupted turn without replaying it; cleanly
			// suspended Actors remain ACTOR_STATE_SUSPENDED.
			if msg.Status == nil {
				msg.Status = &ateapipb.ActorStatus{}
			}
			if msg.Status.State == ateapipb.ActorState_ACTOR_STATE_RUNNING {
				msg.Status.State = ateapipb.ActorState_ACTOR_STATE_CRASHED
			} else {
				msg.Status.State = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
			}
			snaps := make([]ateSnapshotRecord, 0, len(pa.Snapshots))
			for _, ps := range pa.Snapshots {
				snaps = append(snaps, ateSnapshotRecord{
					ID:         ps.ID,
					Generation: ps.Generation,
					URI:        ps.URI,
					DataDir:    rebaseAteapiPath(base, ps.DataDir),
					Fidelity:   ateapipb.SnapshotFidelity_SNAPSHOT_FIDELITY_VOLUMES,
					Owner:      ateapipb.SnapshotOwner_SNAPSHOT_OWNER_ACTOR,
					CreateTime: time.Unix(ps.CreateUnix, 0),
				})
			}
			rec := &ateActorRecord{
				Proto:        &msg,
				EgressPolicy: pol,
				RootfsDir:    rebaseAteapiPath(base, pa.RootfsDir),
				Snapshots:    snaps,
				NextSnapGen:  pa.NextSnapGen,
			}
			syncActorStatusSnapshots(rec)
			b.actors[keyNSName(msg.GetMetadata().GetAtespace(), msg.GetMetadata().GetName())] = rec
		}
		return nil
	})
	b.pruneSupersededSnapshots()
	return nil
}

// pruneSupersededSnapshots drops every Actor's snapshots but its latest, as SuspendActor does at each suspend: only
// the latest is ever restored (RevertActor, a resume after restart). An Actor that never suspends again would
// otherwise keep each older copy of its whole data for as long as it exists. The records change at load; the copies'
// data is removed in the background, since removing many copies takes longer than the emulator may take to start.
func (b *ateapiBridge) pruneSupersededSnapshots() {
	var superseded []string
	for _, rec := range b.actors {
		if len(rec.Snapshots) <= 1 {
			continue
		}
		superseded = append(superseded, b.dropSupersededSnapshotsLocked(rec)...)
		b.persistActor(rec)
	}
	go removeSnapshotData(superseded)
}

// dropSupersededSnapshotsLocked keeps an Actor's latest snapshot only and answers the older copies' data to remove,
// leaving out a copy a Tag points at (a Tag shares its source Actor's snapshot data rather than copying it). b.mu is
// held, or the bridge is not yet serving; the caller removes the data once it has released b.mu.
func (b *ateapiBridge) dropSupersededSnapshotsLocked(rec *ateActorRecord) []string {
	tagged := map[string]bool{}
	for _, t := range b.tags {
		if t.DataDir != "" {
			tagged[t.DataDir] = true
		}
	}
	var dirs []string
	for _, old := range rec.Snapshots[:len(rec.Snapshots)-1] {
		if old.DataDir != "" && !tagged[old.DataDir] {
			dirs = append(dirs, old.DataDir)
		}
	}
	rec.Snapshots = rec.Snapshots[len(rec.Snapshots)-1:]
	syncActorStatusSnapshots(rec)
	return dirs
}

// removeSnapshotData removes superseded snapshot copies no record refers to any more.
func removeSnapshotData(dirs []string) {
	for _, d := range dirs {
		_ = os.RemoveAll(d)
	}
}

// statePath is a path under the supervisor's own state directory, where the bridge keeps every actor, template,
// snapshot and golden rootfs. A supervisor without one is refused: a relative path would land in whatever the
// working directory is, a source checkout included.
func (b *ateapiBridge) statePath(elem ...string) string {
	if b.sup.dir == "" {
		panic("ateapi bridge: the kagent supervisor has no state directory")
	}
	return filepath.Join(append([]string{b.sup.dir, "ateapi"}, elem...)...)
}

func (b *ateapiBridge) persistAtespace(rec *ateAtespaceRecord) {
	if raw, err := protojson.Marshal(rec.Res); err == nil {
		p := b.statePath("atespaces", rec.Res.GetMetadata().GetName()+".json")
		_ = os.WriteFile(p, raw, 0o600)
	}
}

func (b *ateapiBridge) persistTemplate(rec *ateTemplateRecord) {
	m := rec.Proto.GetMetadata()
	dir := b.statePath("templates", m.GetAtespace())
	_ = os.MkdirAll(dir, 0o755)
	if raw, err := protojson.Marshal(rec.Proto); err == nil {
		_ = os.WriteFile(filepath.Join(dir, m.GetName()+".json"), raw, 0o600)
	}
}

func (b *ateapiBridge) persistTag(rec *ateTagRecord) {
	m := rec.Proto.GetMetadata()
	dir := b.statePath("tags", m.GetAtespace())
	_ = os.MkdirAll(dir, 0o755)
	if praw, err := protojson.Marshal(rec.Proto); err == nil {
		wrap, _ := json.Marshal(map[string]string{
			"proto":      string(praw),
			"snapshotId": rec.SnapshotID,
			"dataDir":    rec.DataDir,
		})
		_ = os.WriteFile(filepath.Join(dir, m.GetName()+".json"), wrap, 0o600)
	}
}

func (b *ateapiBridge) persistActor(rec *ateActorRecord) {
	m := rec.Proto.GetMetadata()
	dir := b.statePath("actors", m.GetAtespace(), m.GetName())
	_ = os.MkdirAll(dir, 0o755)
	praw, err := protojson.Marshal(rec.Proto)
	if err != nil {
		return
	}
	var egJSON string
	if rec.EgressPolicy != nil {
		if eraw, err := protojson.Marshal(rec.EgressPolicy); err == nil {
			egJSON = string(eraw)
		}
	}
	snaps := make([]persistedSnapshot, 0, len(rec.Snapshots))
	for _, s := range rec.Snapshots {
		snaps = append(snaps, persistedSnapshot{
			ID:         s.ID,
			Generation: s.Generation,
			URI:        s.URI,
			DataDir:    s.DataDir,
			CreateUnix: s.CreateTime.Unix(),
		})
	}
	body, _ := json.Marshal(persistedAteActor{
		Proto:        string(praw),
		EgressPolicy: egJSON,
		RootfsDir:    rec.RootfsDir,
		NextSnapGen:  rec.NextSnapGen,
		Snapshots:    snaps,
	})
	_ = os.WriteFile(filepath.Join(dir, "actor.json"), body, 0o600)
}

func syncActorStatusSnapshots(rec *ateActorRecord) {
	if rec.Proto.Status == nil {
		rec.Proto.Status = &ateapipb.ActorStatus{}
	}
	out := make([]*ateapipb.Snapshot, 0, len(rec.Snapshots))
	for _, s := range rec.Snapshots {
		out = append(out, &ateapipb.Snapshot{
			Uuid:             s.ID,
			Generation:       int32(s.Generation),
			Fidelity:         s.Fidelity,
			Owner:            s.Owner,
			ActorTemplateUid: rec.Proto.GetActorTemplate().GetName(),
			DurableSnapshot: &ateapipb.SnapshotStorage{
				State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED,
				Object: &ateapipb.ObjectSnapshot{
					SnapshotUri: s.URI,
				},
			},
		})
	}
	rec.Proto.Status.Snapshots = out
}

// --- Atespace RPCs ---

func (b *ateapiBridge) CreateAtespace(_ context.Context, req *ateapipb.CreateAtespaceRequest) (*ateapipb.Atespace, error) {
	in := req.GetAtespace()
	name := in.GetMetadata().GetName()
	if name == "" {
		return nil, status.Error(codes.InvalidArgument, "atespace name is required")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	if _, exists := b.atespaces[name]; exists {
		return nil, status.Errorf(codes.AlreadyExists, "atespace %q already exists", name)
	}
	now := timestamppb.Now()
	out := &ateapipb.Atespace{
		Metadata: &ateapipb.ResourceMetadata{
			Name:       name,
			Uid:        newUID(),
			Version:    b.nextVersionLocked(),
			CreateTime: now,
			UpdateTime: now,
		},
	}
	rec := &ateAtespaceRecord{Res: out}
	b.atespaces[name] = rec
	b.persistAtespace(rec)
	return out, nil
}

func (b *ateapiBridge) GetAtespace(_ context.Context, req *ateapipb.GetAtespaceRequest) (*ateapipb.Atespace, error) {
	name := req.GetAtespace().GetName()
	b.mu.Lock()
	defer b.mu.Unlock()
	rec, ok := b.atespaces[name]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "atespace %q not found", name)
	}
	return rec.Res, nil
}

func (b *ateapiBridge) ListAtespaces(_ context.Context, _ *ateapipb.ListAtespacesRequest) (*ateapipb.ListAtespacesResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]*ateapipb.Atespace, 0, len(b.atespaces))
	for _, r := range b.atespaces {
		out = append(out, r.Res)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetMetadata().GetName() < out[j].GetMetadata().GetName() })
	return &ateapipb.ListAtespacesResponse{Atespaces: out}, nil
}

func (b *ateapiBridge) DeleteAtespace(_ context.Context, req *ateapipb.DeleteAtespaceRequest) (*ateapipb.Atespace, error) {
	name := req.GetAtespace().GetName()
	b.mu.Lock()
	defer b.mu.Unlock()
	rec, ok := b.atespaces[name]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "atespace %q not found", name)
	}
	delete(b.atespaces, name)
	_ = os.Remove(b.statePath("atespaces", name+".json"))
	return rec.Res, nil
}

// --- ActorTemplate RPCs + Golden Warmup ---

func (b *ateapiBridge) CreateActorTemplate(ctx context.Context, req *ateapipb.CreateActorTemplateRequest) (*ateapipb.ActorTemplate, error) {
	in := req.GetActorTemplate()
	if in == nil || in.GetMetadata() == nil {
		return nil, status.Error(codes.InvalidArgument, "actor_template metadata is required")
	}
	ns := in.GetMetadata().GetAtespace()
	name := in.GetMetadata().GetName()
	if ns == "" || name == "" {
		return nil, status.Error(codes.InvalidArgument, "actor_template atespace and name are required")
	}
	if len(in.GetContainers()) == 0 {
		return nil, status.Error(codes.InvalidArgument, "actor_template requires at least one container")
	}
	if err := validateActorBucketPrefix(ctx, b.sup.k8sClient, b.sup.Namespace, in); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	k := keyNSName(ns, name)
	b.mu.Lock()
	if _, exists := b.templates[k]; exists {
		b.mu.Unlock()
		return nil, status.Errorf(codes.AlreadyExists, "ActorTemplate %s already exists", k)
	}
	out := cloneActorTemplate(in)
	now := timestamppb.Now()
	out.Metadata.Uid = newUID()
	out.Metadata.Version = b.nextVersionLocked()
	out.Metadata.CreateTime = now
	out.Metadata.UpdateTime = now
	if out.SnapshotConfig == nil {
		out.SnapshotConfig = &ateapipb.SnapshotConfig{}
	}
	out.Status = &ateapipb.ActorTemplateStatus{
		GoldenSnapshotStatus: &ateapipb.GoldenSnapshotStatus{},
	}
	rec := &ateTemplateRecord{Proto: out}
	b.templates[k] = rec
	b.persistTemplate(rec)
	b.mu.Unlock()

	if out.GetSnapshotConfig().GetGoldenSnapshotConfig().GetMode() != ateapipb.GoldenSnapshotMode_GOLDEN_SNAPSHOT_MODE_DISABLED {
		go b.runGoldenWarmup(ns, name, out.GetMetadata().GetUid())
	}
	return cloneActorTemplate(out), nil
}

func (b *ateapiBridge) GetActorTemplate(_ context.Context, req *ateapipb.GetActorTemplateRequest) (*ateapipb.ActorTemplate, error) {
	ref := req.GetActorTemplate()
	k := keyNSName(ref.GetAtespace(), ref.GetName())
	b.mu.Lock()
	defer b.mu.Unlock()
	rec, ok := b.templates[k]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "ActorTemplate %s not found", k)
	}
	return cloneActorTemplate(rec.Proto), nil
}

func (b *ateapiBridge) ListActorTemplates(_ context.Context, req *ateapipb.ListActorTemplatesRequest) (*ateapipb.ListActorTemplatesResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []*ateapipb.ActorTemplate
	for _, r := range b.templates {
		if req.GetAtespace() == "" || r.Proto.GetMetadata().GetAtespace() == req.GetAtespace() {
			out = append(out, cloneActorTemplate(r.Proto))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetMetadata().GetName() < out[j].GetMetadata().GetName() })
	return &ateapipb.ListActorTemplatesResponse{ActorTemplates: out}, nil
}

func (b *ateapiBridge) DeleteActorTemplate(_ context.Context, req *ateapipb.DeleteActorTemplateRequest) (*ateapipb.ActorTemplate, error) {
	ref := req.GetActorTemplate()
	k := keyNSName(ref.GetAtespace(), ref.GetName())
	b.mu.Lock()
	defer b.mu.Unlock()
	rec, ok := b.templates[k]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "ActorTemplate %s not found", k)
	}
	out := cloneActorTemplate(rec.Proto)
	delete(b.templates, k)
	_ = os.Remove(b.statePath("templates", ref.GetAtespace(), ref.GetName()+".json"))
	return out, nil
}

// resumeGoldenWarmups finishes the golden snapshots a previous run left pending, after
// a stop, a crash or a restored backup. kagent waits for them and never recreates them.
func (b *ateapiBridge) resumeGoldenWarmups() {
	b.mu.Lock()
	defer b.mu.Unlock()
	for _, rec := range b.templates {
		if rec.Proto.GetSnapshotConfig().GetGoldenSnapshotConfig().GetMode() == ateapipb.GoldenSnapshotMode_GOLDEN_SNAPSHOT_MODE_DISABLED {
			continue
		}
		golden := rec.Proto.GetStatus().GetGoldenSnapshotStatus()
		if golden.GetGoldenTag() != nil || golden.GetErrorMessage() != "" {
			continue
		}
		m := rec.Proto.GetMetadata()
		go b.runGoldenWarmup(m.GetAtespace(), m.GetName(), m.GetUid())
	}
}

func (b *ateapiBridge) runGoldenWarmup(ns, tplName, tplUID string) {
	ctx, cancel := context.WithTimeout(b.sup.runCtx, 60*time.Second)
	defer cancel()

	// Brief pause so kagent-controller stores BootstrapBinding via RecordRuntimeRevision
	// right after CreateActorTemplate returns, avoiding unnecessary initial retries.
	select {
	case <-ctx.Done():
		return
	case <-time.After(150 * time.Millisecond):
	}

	b.mu.Lock()
	trec, ok := b.templates[keyNSName(ns, tplName)]
	if !ok || trec.Proto.GetMetadata().GetUid() != tplUID {
		b.mu.Unlock()
		return
	}
	tpl := cloneActorTemplate(trec.Proto)
	b.mu.Unlock()

	goldenActorName := tplName + "-golden"
	if len(goldenActorName) > 63 {
		goldenActorName = goldenActorName[:56] + "-golden"
	}
	goldenUID := newUID()
	goldenRootfs := b.statePath("golden", tplUID, "rootfs")
	if err := prepareActorRootfs(goldenRootfs); err != nil {
		b.recordGoldenError(ns, tplName, tplUID, "RootfsError", err.Error())
		return
	}

	// Register a temporary golden Actor so BootstrapService.Get validates GetActor matches
	// identity.ActorUID and ActorTemplate ref while the golden process fetches /config.
	goldenPol := compiledTemplatePolicyToActorPolicy(ns, tpl.GetGoldenEgressPolicy())
	if goldenPol == nil {
		goldenPol = &ateapipb.EgressPolicy{
			Metadata: &ateapipb.ResourceMetadata{Atespace: ns, Name: "default"},
		}
	}
	b.appendAgentEgressRules(ctx, ns, tpl, goldenPol)
	tmpActorKey := keyNSName(ns, goldenActorName)
	tmpActor := &ateActorRecord{
		Proto: &ateapipb.Actor{
			Metadata: &ateapipb.ResourceMetadata{
				Atespace:   ns,
				Name:       goldenActorName,
				Uid:        goldenUID,
				Version:    1,
				CreateTime: timestamppb.Now(),
				UpdateTime: timestamppb.Now(),
			},
			ActorTemplate: &ateapipb.ObjectRef{Atespace: ns, Name: tplName},
			Status:        &ateapipb.ActorStatus{State: ateapipb.ActorState_ACTOR_STATE_RUNNING},
		},
		EgressPolicy: goldenPol,
		RootfsDir:    goldenRootfs,
	}
	b.mu.Lock()
	b.actors[tmpActorKey] = tmpActor
	b.mu.Unlock()

	defer func() {
		tmpActor.Proc.stop()
		b.mu.Lock()
		delete(b.actors, tmpActorKey)
		b.mu.Unlock()
	}()

	proc, err := b.startActorProcess(ctx, tmpActor, tpl)
	if err != nil {
		logs := ""
		if curLogs := b.actorLogsString(ns, goldenActorName); curLogs != "" {
			logs = " | logs: " + tailLines(curLogs, 8)
		}
		b.recordGoldenError(ns, tplName, tplUID, "GoldenInitFailed", err.Error()+logs)
		return
	}
	tmpActor.Proc = proc

	// Stop the golden process before capturing /data so SQLite WAL/bootstrap files flush cleanly.
	proc.stop()

	goldenDataDir := b.statePath("golden", tplUID, "data-snapshot")
	_ = os.RemoveAll(goldenDataDir)
	if err := copyTree(filepath.Join(goldenRootfs, "data"), goldenDataDir); err != nil {
		b.recordGoldenError(ns, tplName, tplUID, "GoldenSnapshotCopyFailed", err.Error())
		return
	}

	tagName := "golden-" + shortDigest(tplName+"-"+tplUID)
	snapUUID := newUID()
	tagRec := &ateTagRecord{
		Proto: &ateapipb.Tag{
			Metadata: &ateapipb.ResourceMetadata{
				Atespace:   ns,
				Name:       tagName,
				Uid:        newUID(),
				CreateTime: timestamppb.Now(),
				UpdateTime: timestamppb.Now(),
			},
			Scope:       ateapipb.TagScope_TAG_SCOPE_ATESPACE,
			SourceActor: &ateapipb.ObjectRef{Atespace: ns, Name: goldenActorName},
			Status: &ateapipb.TagStatus{
				ActorTemplateUid: tplUID,
				Snapshot: &ateapipb.Snapshot{
					Uuid:             snapUUID,
					Generation:       1,
					Owner:            ateapipb.SnapshotOwner_SNAPSHOT_OWNER_TAG,
					Fidelity:         ateapipb.SnapshotFidelity_SNAPSHOT_FIDELITY_VOLUMES,
					ActorTemplateUid: tplUID,
					DurableSnapshot: &ateapipb.SnapshotStorage{
						State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED,
						Object: &ateapipb.ObjectSnapshot{
							SnapshotUri: fmt.Sprintf("snap://%s/%s/%s", ns, tagName, snapUUID),
						},
					},
				},
			},
		},
		SnapshotID: snapUUID,
		DataDir:    goldenDataDir,
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	b.tags[keyNSName(ns, tagName)] = tagRec
	b.persistTag(tagRec)
	cur, ok := b.templates[keyNSName(ns, tplName)]
	if !ok || cur.Proto.GetMetadata().GetUid() != tplUID {
		return
	}
	cur.Proto.Metadata.Version = b.nextVersionLocked()
	cur.Proto.Metadata.UpdateTime = timestamppb.Now()
	cur.Proto.Status = &ateapipb.ActorTemplateStatus{
		GoldenSnapshotStatus: &ateapipb.GoldenSnapshotStatus{
			GoldenTag:    &ateapipb.ObjectRef{Atespace: ns, Name: tagName},
			SnapshotTime: timestamppb.Now(),
		},
	}
	b.persistTemplate(cur)
}

func (b *ateapiBridge) recordGoldenError(ns, tplName, tplUID, reason, detail string) {
	b.mu.Lock()
	defer b.mu.Unlock()
	cur, ok := b.templates[keyNSName(ns, tplName)]
	if !ok || cur.Proto.GetMetadata().GetUid() != tplUID {
		return
	}
	msg := reason + ": " + detail
	if len(msg) > 4000 {
		msg = msg[:4000]
	}
	cur.Proto.Metadata.Version = b.nextVersionLocked()
	cur.Proto.Status = &ateapipb.ActorTemplateStatus{
		GoldenSnapshotStatus: &ateapipb.GoldenSnapshotStatus{ErrorMessage: msg},
	}
	b.persistTemplate(cur)
}

// --- Actor Lifecycle RPCs ---

func (b *ateapiBridge) GetActor(_ context.Context, req *ateapipb.GetActorRequest) (*ateapipb.Actor, error) {
	ref := req.GetActor()
	k := keyNSName(ref.GetAtespace(), ref.GetName())
	b.mu.Lock()
	defer b.mu.Unlock()
	rec, ok := b.actors[k]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "Actor %s not found", k)
	}
	if rec.Proto.GetStatus().GetState() == ateapipb.ActorState_ACTOR_STATE_RUNNING && !rec.Proc.running() {
		rec.Proto.Status.State = ateapipb.ActorState_ACTOR_STATE_CRASHED
		b.persistActor(rec)
	}
	return cloneActor(rec.Proto), nil
}

func (b *ateapiBridge) ListActors(_ context.Context, req *ateapipb.ListActorsRequest) (*ateapipb.ListActorsResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []*ateapipb.Actor
	for _, r := range b.actors {
		if req.GetAtespace() == "" || r.Proto.GetMetadata().GetAtespace() == req.GetAtespace() {
			out = append(out, cloneActor(r.Proto))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].GetMetadata().GetName() < out[j].GetMetadata().GetName() })
	return &ateapipb.ListActorsResponse{Actors: out}, nil
}

func (b *ateapiBridge) CreateActor(ctx context.Context, req *ateapipb.CreateActorRequest) (*ateapipb.Actor, error) {
	in := req.GetActor()
	if in == nil || in.GetMetadata() == nil {
		return nil, status.Error(codes.InvalidArgument, "actor metadata is required")
	}
	ns := in.GetMetadata().GetAtespace()
	name := in.GetMetadata().GetName()
	if ns == "" || name == "" {
		return nil, status.Error(codes.InvalidArgument, "actor atespace and name are required")
	}
	tref := in.GetActorTemplate()
	tkey := keyNSName(tref.GetAtespace(), tref.GetName())

	// The template check and the seed copy run under the new Actor's lifecycle lock only, never b.mu: every other
	// Actor's operations go on while one is created.
	akey := keyNSName(ns, name)
	unlock, err := b.lockActor(ctx, akey)
	if err != nil {
		return nil, err
	}
	defer unlock()
	b.mu.Lock()
	if _, exists := b.actors[akey]; exists {
		b.mu.Unlock()
		return nil, status.Errorf(codes.AlreadyExists, "Actor %s already exists", akey)
	}
	trec, ok := b.templates[tkey]
	if !ok {
		b.mu.Unlock()
		return nil, status.Errorf(codes.FailedPrecondition, "ActorTemplate %s not found", tkey)
	}
	tpl := cloneActorTemplate(trec.Proto)
	tagRef := in.GetSourceTag()
	if tagRef == nil {
		tagRef = tpl.GetStatus().GetGoldenSnapshotStatus().GetGoldenTag()
	}
	var seedDataDir string
	if tagRef != nil {
		if tg, ok := b.tags[keyNSName(tagRef.GetAtespace(), tagRef.GetName())]; ok {
			seedDataDir = tg.DataDir
		}
	}
	b.mu.Unlock()

	if err := validateActorBucketPrefix(ctx, b.sup.k8sClient, b.sup.Namespace, tpl); err != nil {
		return nil, status.Error(codes.PermissionDenied, err.Error())
	}

	rootfsDir := b.statePath("actors", ns, name, "rootfs")
	// An Actor that does not exist owns no files: what a creation that failed half way left is cleared first.
	if err := os.RemoveAll(rootfsDir); err != nil {
		return nil, status.Errorf(codes.Internal, "clearing the files of an earlier Actor %s: %v", akey, err)
	}
	if err := prepareActorRootfs(rootfsDir); err != nil {
		return nil, status.Errorf(codes.Internal, "%v", err)
	}
	if seedDataDir != "" {
		if err := snapshotTree(seedDataDir, filepath.Join(rootfsDir, "data"), map[string]bool{}); err != nil {
			return nil, status.Errorf(codes.Internal, "seeding actor /data from snapshot: %v", err)
		}
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	now := timestamppb.Now()
	out := cloneActor(in)
	out.Metadata.Uid = newUID()
	out.Metadata.Version = b.nextVersionLocked()
	out.Metadata.CreateTime = now
	out.Metadata.UpdateTime = now
	out.Status = &ateapipb.ActorStatus{
		State: ateapipb.ActorState_ACTOR_STATE_SUSPENDED,
	}
	rec := &ateActorRecord{
		Proto:     out,
		RootfsDir: rootfsDir,
	}
	b.actors[akey] = rec
	b.persistActor(rec)
	return cloneActor(out), nil
}

func (b *ateapiBridge) UpdateActor(_ context.Context, req *ateapipb.UpdateActorRequest) (*ateapipb.Actor, error) {
	in := req.GetActor()
	if in == nil || in.GetMetadata() == nil {
		return nil, status.Error(codes.InvalidArgument, "actor is required")
	}
	k := keyNSName(in.GetMetadata().GetAtespace(), in.GetMetadata().GetName())
	b.mu.Lock()
	defer b.mu.Unlock()
	rec, ok := b.actors[k]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "Actor %s not found", k)
	}
	if in.GetActorTemplate() != nil {
		rec.Proto.ActorTemplate = in.GetActorTemplate()
	}
	if in.GetWorkerSelector() != nil {
		rec.Proto.WorkerSelector = in.GetWorkerSelector()
	}
	rec.Proto.Metadata.Version = b.nextVersionLocked()
	rec.Proto.Metadata.UpdateTime = timestamppb.Now()
	b.persistActor(rec)
	return cloneActor(rec.Proto), nil
}

// lockActor takes one Actor's lifecycle lock, as Substrate serializes an Actor's lifecycle operations: a resume, a
// suspend, a revert and a delete of one Actor run one at a time, so none of them sees the Actor half way through
// another (a suspend taking away the process a resume just answered RUNNING for). Only the Actor's own operations
// wait: b.mu is never held while an operation stops a process or copies its data.
func (b *ateapiBridge) lockActor(ctx context.Context, k string) (func(), error) {
	b.mu.Lock()
	if b.lifecycle == nil {
		b.lifecycle = map[string]chan struct{}{}
	}
	l, ok := b.lifecycle[k]
	if !ok {
		l = make(chan struct{}, 1)
		b.lifecycle[k] = l
	}
	b.mu.Unlock()
	select {
	case l <- struct{}{}:
		return func() { <-l }, nil
	case <-ctx.Done():
		return nil, status.FromContextError(ctx.Err()).Err()
	}
}

// ResumeActor is idempotent, as Substrate's is: a resume waiting on another's lock finds the Actor RUNNING and answers
// it. Two starts would each answer RUNNING, and the later would stop the earlier's process under the turn its owner had
// already dispatched to it, leaving that turn neither finished nor failed, since the Actor never crashed.
func (b *ateapiBridge) ResumeActor(ctx context.Context, req *ateapipb.ResumeActorRequest) (*ateapipb.ResumeActorResponse, error) {
	unlock, err := b.lockActor(ctx, keyNSName(req.GetActor().GetAtespace(), req.GetActor().GetName()))
	if err != nil {
		return nil, err
	}
	defer unlock()
	return b.resumeActor(ctx, req)
}

// resumeRunning resumes an Actor and answers its running process, both under its lifecycle lock, so the process a
// caller reaches is the one the resume answered for: a suspend that follows takes it away only after the caller has it.
func (b *ateapiBridge) resumeRunning(ctx context.Context, atespace, name string) (*actorProcHandle, error) {
	k := keyNSName(atespace, name)
	unlock, err := b.lockActor(ctx, k)
	if err != nil {
		return nil, err
	}
	defer unlock()
	if _, err := b.resumeActor(ctx, &ateapipb.ResumeActorRequest{Actor: &ateapipb.ObjectRef{Atespace: atespace, Name: name}}); err != nil {
		return nil, err
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	rec := b.actors[k]
	if rec == nil || rec.Proc == nil {
		return nil, status.Errorf(codes.Internal, "actor %s/%s answered RUNNING with no process", atespace, name)
	}
	return rec.Proc, nil
}

func (b *ateapiBridge) resumeActor(ctx context.Context, req *ateapipb.ResumeActorRequest) (*ateapipb.ResumeActorResponse, error) {
	ref := req.GetActor()
	k := keyNSName(ref.GetAtespace(), ref.GetName())
	b.mu.Lock()
	rec, ok := b.actors[k]
	if !ok {
		b.mu.Unlock()
		return nil, status.Errorf(codes.NotFound, "Actor %s not found", k)
	}
	if rec.Proto.GetStatus().GetState() == ateapipb.ActorState_ACTOR_STATE_RUNNING && rec.Proc.running() {
		out := cloneActor(rec.Proto)
		b.mu.Unlock()
		return &ateapipb.ResumeActorResponse{Actor: out}, nil
	}
	// A RUNNING actor whose process is gone crashed, as GetActor reports it.
	if rec.Proto.GetStatus().GetState() == ateapipb.ActorState_ACTOR_STATE_RUNNING {
		rec.Proto.Status.State = ateapipb.ActorState_ACTOR_STATE_CRASHED
		b.persistActor(rec)
	}
	// As Substrate's ResumeActor: a CRASHED actor resumes only after a revert, so its owner (kagent's crash
	// recovery) learns of the crash and settles the work it interrupted rather than the actor silently restarting.
	if rec.Proto.GetStatus().GetState() == ateapipb.ActorState_ACTOR_STATE_CRASHED {
		b.mu.Unlock()
		return nil, status.Errorf(codes.FailedPrecondition, "actor %s is CRASHED: revert it before resuming", k)
	}
	tkey := keyNSName(rec.Proto.GetActorTemplate().GetAtespace(), rec.Proto.GetActorTemplate().GetName())
	trec, ok := b.templates[tkey]
	if !ok {
		b.mu.Unlock()
		return nil, status.Errorf(codes.FailedPrecondition, "ActorTemplate %s missing", tkey)
	}
	tpl := cloneActorTemplate(trec.Proto)
	recCopy := cloneActorRecordMeta(rec)
	b.mu.Unlock()

	proc, err := b.startActorProcess(ctx, recCopy, tpl)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "resuming actor %s: %v", k, err)
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	cur, ok := b.actors[k]
	if !ok {
		proc.stop()
		return nil, status.Errorf(codes.NotFound, "Actor %s deleted during resume", k)
	}
	if cur.Proc != nil && cur.Proc != proc {
		cur.Proc.stop()
	}
	cur.Proc = proc
	cur.Proto.Metadata.Version = b.nextVersionLocked()
	cur.Proto.Metadata.UpdateTime = timestamppb.Now()
	cur.Proto.Status.State = ateapipb.ActorState_ACTOR_STATE_RUNNING
	b.persistActor(cur)
	return &ateapipb.ResumeActorResponse{Actor: cloneActor(cur.Proto)}, nil
}

func (b *ateapiBridge) SuspendActor(ctx context.Context, req *ateapipb.SuspendActorRequest) (*ateapipb.SuspendActorResponse, error) {
	ref := req.GetActor()
	ns, actorName := ref.GetAtespace(), ref.GetName()
	k := keyNSName(ns, actorName)
	// Each step's time is written to the Actor's log: a suspend that outlasts its caller's deadline names the step.
	started := time.Now()
	var locked, stopped, captured time.Time
	defer func() {
		ms := func(t time.Time) int64 {
			if t.IsZero() {
				return -1
			}
			return t.Sub(started).Milliseconds()
		}
		b.ensureActorLogSink(ns, actorName).WriteBanner(fmt.Sprintf(
			"=== kakt-actor suspend %s/%s locked_ms=%d stopped_ms=%d captured_ms=%d done_ms=%d ===",
			ns, actorName, ms(locked), ms(stopped), ms(captured), time.Since(started).Milliseconds()))
	}()
	unlock, err := b.lockActor(ctx, k)
	if err != nil {
		return nil, err
	}
	defer unlock()
	locked = time.Now()
	b.mu.Lock()
	rec, ok := b.actors[k]
	if !ok {
		b.mu.Unlock()
		return nil, status.Errorf(codes.NotFound, "Actor %s not found", k)
	}
	proc := rec.Proc
	rec.Proc = nil
	b.mu.Unlock()

	if proc != nil {
		proc.stop()
	}
	stopped = time.Now()

	// The copy runs outside b.mu, under the Actor's lifecycle lock only: no other operation on this Actor runs
	// meanwhile, and every other Actor's operations and routed requests go on.
	snapID := newUID()
	snapDir := b.statePath("snapshots", ns, actorName, snapID)
	_ = os.RemoveAll(snapDir)
	if err := snapshotTree(filepath.Join(rec.RootfsDir, "data"), snapDir, snapshotDerivedDirs); err != nil {
		return nil, status.Errorf(codes.Internal, "capturing actor snapshot: %v", err)
	}
	captured = time.Now()

	b.mu.Lock()
	defer b.mu.Unlock()
	rec, ok = b.actors[k]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "Actor %s not found", k)
	}
	gen := rec.NextSnapGen + 1
	rec.NextSnapGen = gen
	uri := fmt.Sprintf("snap://%s/%s/%s", ns, actorName, snapID)
	rec.Snapshots = append(rec.Snapshots, ateSnapshotRecord{
		ID:         snapID,
		Generation: gen,
		URI:        uri,
		DataDir:    snapDir,
		Fidelity:   ateapipb.SnapshotFidelity_SNAPSHOT_FIDELITY_VOLUMES,
		Owner:      ateapipb.SnapshotOwner_SNAPSHOT_OWNER_ACTOR,
		CreateTime: time.Now(),
	})
	// Only the latest snapshot is ever restored (RevertActor, a resume after restart): each suspend copies the
	// Actor's whole data, so the superseded copies are removed and an Actor keeps one however often it suspends.
	superseded := b.dropSupersededSnapshotsLocked(rec)
	go removeSnapshotData(superseded)
	rec.Proto.Status.State = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
	rec.Proto.Metadata.Version = b.nextVersionLocked()
	rec.Proto.Metadata.UpdateTime = timestamppb.Now()
	b.persistActor(rec)
	return &ateapipb.SuspendActorResponse{Actor: cloneActor(rec.Proto)}, nil
}

// snapshotTree copies an Actor's data into a snapshot, or a snapshot back into the Actor, without the directories
// whose base name is in skip, each file as a copy-on-write clone where the platform has one (cloneSnapshotFile).
func snapshotTree(src, dst string, skip map[string]bool) error {
	return filepath.WalkDir(src, func(p string, d os.DirEntry, err error) error {
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(src, p)
		if err != nil {
			return err
		}
		target := filepath.Join(dst, rel)
		if d.IsDir() {
			if p != src && skip[d.Name()] {
				return filepath.SkipDir
			}
			return os.MkdirAll(target, 0o755)
		}
		info, err := d.Info()
		if err != nil {
			return err
		}
		if info.Mode()&os.ModeSymlink != 0 {
			link, err := os.Readlink(p)
			if err != nil {
				return err
			}
			return os.Symlink(link, target)
		}
		if !info.Mode().IsRegular() {
			return nil // sockets and pipes are a running process's, never data to restore
		}
		return cloneSnapshotFile(p, target, info.Mode()&0o777)
	})
}

// snapshotDerivedDirs are the directories an Actor snapshot leaves out: installed dependencies, build output and
// tool caches, which an install or a build brings back. Each suspend copies the Actor's whole data volume, so these
// would otherwise make every session's snapshot gigabytes of package stores.
var snapshotDerivedDirs = map[string]bool{
	"node_modules": true,
	".expo":        true,
	".next":        true,
	"dist":         true,
	"build":        true,
	"web-build":    true,
	".cache":       true, // XDG cache home
	"Caches":       true, // macOS cache home (~/Library/Caches), where pnpm keeps its metadata cache
	"pnpm-home":    true, // PNPM_HOME, which holds pnpm's package store
	".turbo":       true,
	"__pycache__":  true,
	".venv":        true,
}

func (b *ateapiBridge) RevertActor(ctx context.Context, req *ateapipb.RevertActorRequest) (*ateapipb.RevertActorResponse, error) {
	ref := req.GetActor()
	k := keyNSName(ref.GetAtespace(), ref.GetName())
	unlock, err := b.lockActor(ctx, k)
	if err != nil {
		return nil, err
	}
	defer unlock()
	b.mu.Lock()
	rec, ok := b.actors[k]
	if !ok {
		b.mu.Unlock()
		return nil, status.Errorf(codes.NotFound, "Actor %s not found", k)
	}
	proc := rec.Proc
	rec.Proc = nil
	b.mu.Unlock()

	if proc != nil {
		proc.stop()
	}

	// Restored outside b.mu, under the Actor's lifecycle lock only (as SuspendActor's copy).
	b.mu.Lock()
	var latest *ateSnapshotRecord
	if len(rec.Snapshots) > 0 {
		l := rec.Snapshots[len(rec.Snapshots)-1]
		latest = &l
	}
	dataDir := filepath.Join(rec.RootfsDir, "data")
	b.mu.Unlock()
	if latest != nil {
		// The data the Actor had is moved aside and removed in the background: removing a sandbox's installed
		// dependencies takes longer than a revert may take.
		if _, err := os.Stat(dataDir); err == nil {
			discarded := dataDir + ".reverted-" + newUID()
			if err := os.Rename(dataDir, discarded); err != nil {
				return nil, status.Errorf(codes.Internal, "reverting actor %s: %v", k, err)
			}
			go removeSnapshotData([]string{discarded})
		}
		if err := os.MkdirAll(dataDir, 0o755); err != nil {
			return nil, status.Errorf(codes.Internal, "reverting actor %s: %v", k, err)
		}
		if latest.DataDir != "" {
			if err := snapshotTree(latest.DataDir, dataDir, map[string]bool{}); err != nil {
				return nil, status.Errorf(codes.Internal, "reverting actor %s: %v", k, err)
			}
		}
	}

	b.mu.Lock()
	defer b.mu.Unlock()
	rec.Proto.Status.State = ateapipb.ActorState_ACTOR_STATE_SUSPENDED
	rec.Proto.Metadata.Version = b.nextVersionLocked()
	rec.Proto.Metadata.UpdateTime = timestamppb.Now()
	b.persistActor(rec)
	return &ateapipb.RevertActorResponse{Actor: cloneActor(rec.Proto)}, nil
}

func (b *ateapiBridge) DeleteActor(ctx context.Context, req *ateapipb.DeleteActorRequest) (*ateapipb.Actor, error) {
	ref := req.GetActor()
	ns, actorName := ref.GetAtespace(), ref.GetName()
	k := keyNSName(ns, actorName)
	unlock, err := b.lockActor(ctx, k)
	if err != nil {
		return nil, err
	}
	defer unlock()
	b.mu.Lock()
	rec, ok := b.actors[k]
	if !ok {
		b.mu.Unlock()
		return nil, status.Errorf(codes.NotFound, "Actor %s not found", k)
	}
	proc := rec.Proc
	out := cloneActor(rec.Proto)
	delete(b.actors, k)
	b.mu.Unlock()

	if proc != nil {
		proc.stop()
	}
	_ = os.RemoveAll(b.statePath("actors", ns, actorName))
	_ = os.RemoveAll(b.statePath("snapshots", ns, actorName))
	return out, nil
}

// --- EgressPolicy RPCs ---

func (b *ateapiBridge) GetActorEgressPolicy(_ context.Context, req *ateapipb.GetActorEgressPolicyRequest) (*ateapipb.EgressPolicy, error) {
	k := keyNSName(req.GetActor().GetAtespace(), req.GetActor().GetName())
	b.mu.Lock()
	defer b.mu.Unlock()
	rec, ok := b.actors[k]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "Actor %s not found", k)
	}
	if rec.EgressPolicy == nil {
		return nil, status.Errorf(codes.NotFound, "EgressPolicy for Actor %s not found", k)
	}
	return cloneEgressPolicy(rec.EgressPolicy), nil
}

func (b *ateapiBridge) CreateActorEgressPolicy(_ context.Context, req *ateapipb.CreateActorEgressPolicyRequest) (*ateapipb.EgressPolicy, error) {
	return b.upsertActorEgressPolicy(req.GetActor().GetAtespace(), req.GetActor().GetName(), req.GetEgressPolicy(), true)
}

func (b *ateapiBridge) UpdateActorEgressPolicy(_ context.Context, req *ateapipb.UpdateActorEgressPolicyRequest) (*ateapipb.EgressPolicy, error) {
	return b.upsertActorEgressPolicy(req.GetActor().GetAtespace(), req.GetActor().GetName(), req.GetEgressPolicy(), false)
}

func (b *ateapiBridge) upsertActorEgressPolicy(atespace, actorName string, pol *ateapipb.EgressPolicy, createOnly bool) (*ateapipb.EgressPolicy, error) {
	if pol == nil {
		return nil, status.Error(codes.InvalidArgument, "egress_policy is required")
	}
	k := keyNSName(atespace, actorName)
	b.mu.Lock()
	defer b.mu.Unlock()
	rec, ok := b.actors[k]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "Actor %s not found", k)
	}
	if createOnly && rec.EgressPolicy != nil {
		return nil, status.Errorf(codes.AlreadyExists, "EgressPolicy already exists for Actor %s", k)
	}
	out := cloneEgressPolicy(pol)
	if out.Metadata == nil {
		out.Metadata = &ateapipb.ResourceMetadata{}
	}
	out.Metadata.Atespace = atespace
	out.Metadata.Name = "default"
	if out.Metadata.Uid == "" {
		out.Metadata.Uid = newUID()
	}
	out.Metadata.Version = b.nextVersionLocked()
	out.Metadata.UpdateTime = timestamppb.Now()
	rec.EgressPolicy = out
	b.persistActor(rec)
	return cloneEgressPolicy(out), nil
}

func (b *ateapiBridge) DeleteActorEgressPolicy(_ context.Context, req *ateapipb.DeleteActorEgressPolicyRequest) (*ateapipb.EgressPolicy, error) {
	k := keyNSName(req.GetActor().GetAtespace(), req.GetActor().GetName())
	b.mu.Lock()
	defer b.mu.Unlock()
	rec, ok := b.actors[k]
	if !ok || rec.EgressPolicy == nil {
		return nil, status.Errorf(codes.NotFound, "EgressPolicy for Actor %s not found", k)
	}
	out := cloneEgressPolicy(rec.EgressPolicy)
	rec.EgressPolicy = nil
	b.persistActor(rec)
	return out, nil
}

// --- Tag + MintActorJwt RPCs ---

func (b *ateapiBridge) GetTag(_ context.Context, req *ateapipb.GetTagRequest) (*ateapipb.Tag, error) {
	ref := req.GetTag()
	k := keyNSName(ref.GetAtespace(), ref.GetName())
	b.mu.Lock()
	defer b.mu.Unlock()
	rec, ok := b.tags[k]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "Tag %s not found", k)
	}
	return rec.Proto, nil
}

func (b *ateapiBridge) ListTags(_ context.Context, req *ateapipb.ListTagsRequest) (*ateapipb.ListTagsResponse, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	var out []*ateapipb.Tag
	for _, r := range b.tags {
		if req.GetAtespace() == "" || r.Proto.GetMetadata().GetAtespace() == req.GetAtespace() {
			out = append(out, r.Proto)
		}
	}
	return &ateapipb.ListTagsResponse{Tags: out}, nil
}

func (b *ateapiBridge) CreateTag(_ context.Context, req *ateapipb.CreateTagRequest) (*ateapipb.Tag, error) {
	in := req.GetTag()
	ns := in.GetMetadata().GetAtespace()
	name := in.GetMetadata().GetName()
	if ns == "" || name == "" {
		return nil, status.Error(codes.InvalidArgument, "tag atespace and name are required")
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	var (
		dataDir  string
		tplUID   string
		snapUUID = newUID()
	)
	if ref := in.GetSourceActor(); ref != nil {
		if rec, ok := b.actors[keyNSName(ref.GetAtespace(), ref.GetName())]; ok {
			if len(rec.Snapshots) > 0 {
				last := rec.Snapshots[len(rec.Snapshots)-1]
				dataDir = last.DataDir
				if last.ID != "" {
					snapUUID = last.ID
				}
			} else {
				dataDir = filepath.Join(rec.RootfsDir, "data")
			}
			if tref := rec.Proto.GetActorTemplate(); tref != nil {
				if trec, ok := b.templates[keyNSName(tref.GetAtespace(), tref.GetName())]; ok {
					tplUID = trec.Proto.GetMetadata().GetUid()
				}
			}
		}
	}
	tag := &ateapipb.Tag{
		Metadata: &ateapipb.ResourceMetadata{
			Atespace:   ns,
			Name:       name,
			Uid:        newUID(),
			Version:    b.nextVersionLocked(),
			CreateTime: timestamppb.Now(),
			UpdateTime: timestamppb.Now(),
		},
		Scope:       in.GetScope(),
		SourceActor: in.GetSourceActor(),
		Status: &ateapipb.TagStatus{
			ActorTemplateUid: tplUID,
			Snapshot: &ateapipb.Snapshot{
				Uuid:             snapUUID,
				Generation:       1,
				Owner:            ateapipb.SnapshotOwner_SNAPSHOT_OWNER_TAG,
				Fidelity:         ateapipb.SnapshotFidelity_SNAPSHOT_FIDELITY_VOLUMES,
				ActorTemplateUid: tplUID,
				DurableSnapshot: &ateapipb.SnapshotStorage{
					State: ateapipb.SnapshotStorageState_SNAPSHOT_STORAGE_STATE_COMPLETED,
					Object: &ateapipb.ObjectSnapshot{
						SnapshotUri: fmt.Sprintf("snap://%s/%s/%s", ns, name, snapUUID),
					},
				},
			},
		},
	}
	rec := &ateTagRecord{Proto: tag, SnapshotID: snapUUID, DataDir: dataDir}
	b.tags[keyNSName(ns, name)] = rec
	b.persistTag(rec)
	return tag, nil
}

func (b *ateapiBridge) DeleteTag(_ context.Context, req *ateapipb.DeleteTagRequest) (*ateapipb.Tag, error) {
	ref := req.GetTag()
	k := keyNSName(ref.GetAtespace(), ref.GetName())
	b.mu.Lock()
	defer b.mu.Unlock()
	rec, ok := b.tags[k]
	if !ok {
		return nil, status.Errorf(codes.NotFound, "Tag %s not found", k)
	}
	delete(b.tags, k)
	_ = os.Remove(b.statePath("tags", ref.GetAtespace(), ref.GetName()+".json"))
	return rec.Proto, nil
}

func (b *ateapiBridge) MintActorJwt(_ context.Context, req *ateapipb.MintActorJwtRequest) (*ateapipb.MintActorJwtResponse, error) {
	ref := req.GetActor()
	ns, actorName := ref.GetAtespace(), ref.GetName()
	k := keyNSName(ns, actorName)
	b.mu.Lock()
	rec, ok := b.actors[k]
	if !ok {
		b.mu.Unlock()
		return nil, status.Errorf(codes.NotFound, "Actor %s not found", k)
	}
	uid := rec.Proto.GetMetadata().GetUid()
	b.mu.Unlock()

	expSec := int64(300)
	if req.GetExpirationSeconds() > 0 {
		expSec = req.GetExpirationSeconds()
	}
	tok, exp, err := b.sup.MintActorJWT(ns, actorName, uid, req.GetAudiences(), expSec)
	if err != nil {
		return nil, status.Errorf(codes.Internal, "minting actor jwt: %v", err)
	}
	return &ateapipb.MintActorJwtResponse{
		ActorJwt:   tok,
		ExpireTime: timestamppb.New(exp),
	}, nil
}

// --- Process Launch + Per-Actor Proxy / Control Interceptor ---

func (b *ateapiBridge) startActorProcess(ctx context.Context, actor *ateActorRecord, tpl *ateapipb.ActorTemplate) (*actorProcHandle, error) {
	if len(tpl.GetContainers()) == 0 {
		return nil, fmt.Errorf("template %s has no containers", tpl.GetMetadata().GetName())
	}
	c := tpl.GetContainers()[0]
	m := actor.Proto.GetMetadata()
	rootfs := actor.RootfsDir
	if err := prepareActorRootfs(rootfs); err != nil {
		return nil, err
	}

	// Materialize system info files matching real Substrate volume projections.
	if err := os.WriteFile(filepath.Join(rootfs, "run", "kagent", "identity", "name"), []byte(m.GetName()), 0o600); err != nil {
		return nil, err
	}
	trustPEM := b.sup.pki.CABundlePEM
	if len(trustPEM) == 0 {
		trustPEM = b.sup.pki.CACertPEM
	}
	if err := os.WriteFile(filepath.Join(rootfs, "run", "kagent", "egress", "trust-bundle.pem"), trustPEM, 0o644); err != nil {
		return nil, err
	}

	// Materialize OCI ImageVolumeSource artifacts under <rootfs><mountPath>.
	mountByVol := map[string]string{}
	for _, vm := range c.GetVolumeMounts() {
		mountByVol[vm.GetName()] = vm.GetMountPath()
	}
	for _, vol := range tpl.GetVolumes() {
		if imgVol := vol.GetImage(); imgVol != nil && imgVol.GetReference() != "" {
			mp := mountByVol[vol.GetName()]
			if mp == "" {
				continue
			}
			hostDst := filepath.Join(rootfs, filepath.FromSlash(strings.TrimPrefix(mp, "/")))
			_ = os.RemoveAll(hostDst)
			if b.sup.ociRegistry == nil {
				return nil, fmt.Errorf("cannot materialize image volume %q: local OCI registry unavailable", imgVol.GetReference())
			}
			if err := b.sup.ociRegistry.UnpackImageRef(imgVol.GetReference(), hostDst); err != nil {
				return nil, err
			}
		}
	}

	grpcPort, err := allocFreePort()
	if err != nil {
		return nil, err
	}
	readyzPort, err := allocFreePort()
	if err != nil {
		return nil, err
	}
	httpPort, err := allocFreePort()
	if err != nil {
		return nil, err
	}

	// Per-actor egress proxy (HTTP + HTTPS MITMCONNECT + direct gRPC ControlProxy).
	egressAddr, egressSrv, err := b.startActorEgressProxy(m.GetAtespace(), m.GetName(), m.GetUid())
	if err != nil {
		return nil, err
	}
	ctrlTargetPort, ctrlProxySrv, err := b.startActorControlProxy(m.GetAtespace(), m.GetName(), m.GetUid())
	if err != nil {
		_ = egressSrv.Close()
		return nil, err
	}

	cmdSlice, workdir, extraEnv, targetMounts, err := resolveActorCommand(c, b.sup.imageMap)
	if err != nil {
		_ = egressSrv.Close()
		_ = ctrlProxySrv.Close()
		return nil, err
	}

	envMap := map[string]string{}
	for _, e := range os.Environ() {
		if k, v, ok := strings.Cut(e, "="); ok {
			envMap[k] = v
		}
	}
	hostHome := strings.TrimSpace(envMap["HOME"])
	for _, stripKey := range []string{
		"AWS_ACCESS_KEY_ID",
		"AWS_SECRET_ACCESS_KEY",
		"AWS_SESSION_TOKEN",
		"AWS_PROFILE",
		"AWS_DEFAULT_PROFILE",
		"AWS_SHARED_CREDENTIALS_FILE",
		"AWS_CONFIG_FILE",
		"AWS_WEB_IDENTITY_TOKEN_FILE",
		"AWS_ROLE_ARN",
		"AWS_ROLE_SESSION_NAME",
		"AWS_CONTAINER_CREDENTIALS_RELATIVE_URI",
		"AWS_CONTAINER_CREDENTIALS_FULL_URI",
		"AWS_CONTAINER_AUTHORIZATION_TOKEN",
		"AWS_CONTAINER_AUTHORIZATION_TOKEN_FILE",
		"AWS_EC2_METADATA_DISABLED",
		"GOOGLE_APPLICATION_CREDENTIALS",
		"CLOUDSDK_CONFIG",
		"GCE_METADATA_HOST",
		"GCE_METADATA_IP",
		"AZURE_CONFIG_DIR",
		"AZURE_CLIENT_ID",
		"AZURE_CLIENT_SECRET",
		"AZURE_TENANT_ID",
		"AZURE_FEDERATED_TOKEN_FILE",
		"AZURE_AUTHORITY_HOST",
	} {
		delete(envMap, stripKey)
	}
	for _, e := range c.GetEnv() {
		envMap[e.GetName()] = e.GetValue()
	}
	for k, v := range extraEnv {
		envMap[k] = v
	}

	// Isolate home, temp, and cloud credential discovery from the developer's machine.
	actorHome := filepath.Join(rootfs, "home")
	_ = os.MkdirAll(actorHome, 0o755)
	// Named by its path inside the Actor (actor_shim.go), not its place on this machine: a program puts unix sockets in
	// its temp folder, and their path must stay within sun_path (104 bytes) however deep the Actor's root is.
	const actorTmp = "/scratch"
	if err := os.MkdirAll(filepath.Join(rootfs, actorTmp), 0o755); err != nil {
		_ = egressSrv.Close()
		_ = ctrlProxySrv.Close()
		return nil, fmt.Errorf("creating the Actor's temp folder: %w", err)
	}
	// The Actor's private ports (actor_shim.go) belong to its processes: a new start records its own.
	if err := os.RemoveAll(filepath.Join(rootfs, "run", "kakt", "ports")); err != nil {
		_ = egressSrv.Close()
		_ = ctrlProxySrv.Close()
		return nil, fmt.Errorf("clearing Actor private ports: %w", err)
	}
	if hostHome != "" {
		envMap["KAKT_HOST_HOME"] = hostHome
	}
	envMap["HOME"] = actorHome
	envMap["TMPDIR"] = actorTmp
	envMap["TMP"] = actorTmp
	envMap["TEMP"] = actorTmp
	runtimeDir, rErr := actorRuntimeDir(rootfs)
	if rErr != nil {
		_ = egressSrv.Close()
		_ = ctrlProxySrv.Close()
		return nil, rErr
	}
	envMap["XDG_RUNTIME_DIR"] = runtimeDir
	envMap["AWS_EC2_METADATA_DISABLED"] = "true"
	envMap["AWS_SHARED_CREDENTIALS_FILE"] = filepath.Join(rootfs, "run", "kagent", "aws", "credentials")
	envMap["AWS_CONFIG_FILE"] = filepath.Join(rootfs, "run", "kagent", "aws", "config")
	envMap["CLOUDSDK_CONFIG"] = filepath.Join(rootfs, "run", "kagent", "gcloud")
	envMap["AZURE_CONFIG_DIR"] = filepath.Join(rootfs, "run", "kagent", "azure")

	var s3Grant *actorS3Grant
	if b.sup != nil && b.sup.s3 != nil {
		if prefixes := b.resolveActorBucketS3Grants(ctx, m.GetAtespace(), tpl); len(prefixes) > 0 {
			s3Grant = &actorS3Grant{
				AccessKeyID:     "kakt-actor-s3-" + randomTokenHex(8),
				SecretAccessKey: randomTokenHex(16),
				SessionToken:    "kakt-s3-tok-" + randomTokenHex(16),
				AuthToken:       "Bearer " + randomTokenHex(16),
				AllowedPrefixes: prefixes,
			}
			envMap["AWS_CONTAINER_CREDENTIALS_FULL_URI"] = egressAddr + "/__kakt/aws-credentials"
			envMap["AWS_CONTAINER_AUTHORIZATION_TOKEN"] = s3Grant.AuthToken
			if b.sup.s3.Region != "" {
				envMap["AWS_REGION"] = b.sup.s3.Region
				envMap["AWS_DEFAULT_REGION"] = b.sup.s3.Region
			}
		}
	}
	b.mu.Lock()
	if rec, ok := b.actors[keyNSName(m.GetAtespace(), m.GetName())]; ok {
		rec.S3Grant = s3Grant
	}
	b.mu.Unlock()

	// Override trust bundle vars to use host path so both shimmed and unshimmed children verify LocalPKI.
	trustHostPath := filepath.Join(rootfs, "run", "kagent", "egress", "trust-bundle.pem")
	for _, k := range []string{"SSL_CERT_FILE", "REQUESTS_CA_BUNDLE", "AWS_CA_BUNDLE", "NODE_EXTRA_CA_CERTS", "CURL_CA_BUNDLE", "GIT_SSL_CAINFO"} {
		envMap[k] = trustHostPath
	}
	envMap["SSL_CERT_DIR"] = filepath.Join(rootfs, "run", "kagent", "egress")

	envMap["HOST"] = "127.0.0.1"
	envMap["PORT"] = strconv.Itoa(httpPort)
	envMap["HTTP_PROXY"] = egressAddr
	envMap["HTTPS_PROXY"] = egressAddr
	envMap["ALL_PROXY"] = egressAddr
	envMap["http_proxy"] = egressAddr
	envMap["https_proxy"] = egressAddr
	envMap["all_proxy"] = egressAddr
	delete(envMap, "NO_PROXY")
	delete(envMap, "no_proxy")

	envMap[actorShimEnvKey()] = b.sup.resolved.ActorShimLib
	// The shim presents cluster paths, but the host's file watching (FSEvents, inotify) watches real paths, so a watcher
	// on /data or /workspace never hears a change. The watchers' own polling modes, as dev containers set them.
	envMap["CHOKIDAR_USEPOLLING"] = "true"
	envMap["WATCHPACK_POLLING"] = "true"
	if b.sup.resolved.UnsipRoot != "" {
		envMap["KAKT_UNSIP_ROOT"] = b.sup.resolved.UnsipRoot
	}
	if realRoot, err := filepath.EvalSymlinks(rootfs); err == nil {
		rootfs = realRoot
	}
	envMap["KAKT_ACTOR_ROOT"] = rootfs
	// The Actor's unix sockets live in a short directory of its own (the shim maps their virtual paths there): a path
	// under its root would exceed the socket address's length.
	socketDir := actorSocketDir(rootfs)
	if err := os.MkdirAll(socketDir, 0o700); err != nil {
		return nil, fmt.Errorf("actor socket directory %s: %w", socketDir, err)
	}
	envMap["KAKT_ACTOR_SOCKET_DIR"] = socketDir
	if b.sup.npmRegistry != nil && b.sup.npmRegistry.URL() != "" {
		npmURL := b.sup.npmRegistry.URL()
		envMap["KAKT_NPM_REGISTRY"] = npmURL
		envMap["npm_config_registry"] = npmURL
		envMap["NPM_CONFIG_REGISTRY"] = npmURL
		// Corepack (the pnpm and yarn shims node ships) reads its own variable for the same registry.
		envMap["COREPACK_NPM_REGISTRY"] = npmURL
		// pnpm 11 reads its settings from pnpm_config_* only, never npm_config_*: each package manager is told of the registry.
		envMap["pnpm_config_registry"] = npmURL
	}
	envMap["KAKT_ACTOR_GRPC_PORT"] = strconv.Itoa(grpcPort)
	envMap["KAKT_ACTOR_READYZ_PORT"] = strconv.Itoa(readyzPort)
	envMap["KAKT_ACTOR_HTTP_PORT"] = strconv.Itoa(httpPort)
	envMap["KAKT_ACTOR_CTRL_VIRTUAL_PORT"] = strconv.Itoa(b.sup.ctrlVirtualPort)
	envMap["KAKT_ACTOR_CTRL_TARGET_PORT"] = strconv.Itoa(ctrlTargetPort)

	if b.sup.events != nil {
		_ = b.sup.events // recorded on start below
	}

	envList := make([]string, 0, len(envMap))
	keys := make([]string, 0, len(envMap))
	for k := range envMap {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	for _, k := range keys {
		envList = append(envList, k+"="+envMap[k])
	}

	spawnCmd := resolveActorCommandInvocation(cmdSlice, b.sup.resolved.UnsipRoot, envMap["PATH"])
	var execName string
	var execArgs []string
	switch runtime.GOOS {
	case "darwin":
		sandboxExecPath, sErr := exec.LookPath("sandbox-exec")
		if sErr != nil {
			_ = egressSrv.Close()
			_ = ctrlProxySrv.Close()
			return nil, fmt.Errorf("host-mode Actor filesystem containment requires macOS sandbox-exec (not found); use Linux VM mode (ADR-124) instead: %w", sErr)
		}
		profile, pErr := buildDarwinActorSandboxProfile(
			rootfs,
			workdir,
			hostHome,
			envMap["AGENT_SDK_COMPUTER_DIR"],
			b.sup.resolved.ActorShimLib,
			b.sup.resolved.UnsipRoot,
			// The command resolved on the Actor's own PATH, and what is spawned for it (a script's interpreter).
			[]string{resolveActorCommandPath(cmdSlice[0], "", envMap["PATH"]), spawnCmd[0]},
			targetMounts,
		)
		if pErr != nil {
			_ = egressSrv.Close()
			_ = ctrlProxySrv.Close()
			return nil, pErr
		}
		profilePath := filepath.Join(filepath.Dir(rootfs), "sandbox.sb")
		if wErr := os.WriteFile(profilePath, []byte(profile), 0o600); wErr != nil {
			_ = egressSrv.Close()
			_ = ctrlProxySrv.Close()
			return nil, fmt.Errorf("writing Actor sandbox profile: %w", wErr)
		}
		execName = sandboxExecPath
		execArgs = []string{"-f", profilePath}
		if b.sup.resolved.ActorShimLib != "" {
			// sandbox-exec is SIP-protected and strips DYLD_INSERT_LIBRARIES from its own env;
			// /usr/bin/env re-injects it for the non-SIP Actor child process.
			execArgs = append(execArgs, "/usr/bin/env", actorShimEnvKey()+"="+b.sup.resolved.ActorShimLib)
		}
		execArgs = append(execArgs, spawnCmd...)
	default:
		_ = egressSrv.Close()
		_ = ctrlProxySrv.Close()
		return nil, fmt.Errorf("host-mode Actor filesystem containment is not supported on %s; use Linux VM mode (ADR-124) instead", runtime.GOOS)
	}

	logSink := b.ensureActorLogSink(m.GetAtespace(), m.GetName())
	logSink.WriteBanner(fmt.Sprintf("=== kakt-actor start %s/%s ts=%s cmd=%q ===", m.GetAtespace(), m.GetName(), time.Now().UTC().Format(time.RFC3339), spawnCmd))

	// A process left from an earlier run of this Actor (its root was killed outside kakt, or kakt itself ended)
	// ends before the Actor starts again, as a pod's containers start in a fresh cgroup: it would otherwise hold the
	// Actor's ports and files beside the new run.
	signalGroups(actorMemberGroups(rootfs), syscall.SIGKILL)

	cmd := exec.Command(execName, execArgs...)
	if workdir != "" {
		cmd.Dir = workdir
	} else {
		cmd.Dir = filepath.Join(rootfs, "data")
	}
	cmd.Env = envList
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Stdout = logSink
	cmd.Stderr = logSink
	if err := cmd.Start(); err != nil {
		logSink.WriteBanner(fmt.Sprintf("=== kakt-actor start-error %s/%s: %v ===", m.GetAtespace(), m.GetName(), err))
		_ = egressSrv.Close()
		_ = ctrlProxySrv.Close()
		return nil, fmt.Errorf("starting actor %s/%s: %w", m.GetAtespace(), m.GetName(), err)
	}

	done := make(chan struct{})
	go func() {
		_, _ = cmd.Process.Wait()
		_ = os.Remove(runtimeDir)
		close(done)
	}()

	pgid, _ := syscall.Getpgid(cmd.Process.Pid)
	handle := &actorProcHandle{
		cmd:          cmd,
		pgid:         pgid,
		grpcPort:     grpcPort,
		readyzPort:   readyzPort,
		httpPort:     httpPort,
		rootfs:       rootfs,
		ctrlProxySrv: ctrlProxySrv,
		egressSrv:    egressSrv,
		logs:         logSink,
		done:         done,
	}

	// Wait for WakeupProbe (/readyz -> 200) if configured, then verify gRPC port responds.
	probePath := "/readyz"
	if p := c.GetWakeupProbe().GetHttpGet().GetPath(); p != "" {
		probePath = p
	}
	probePort := readyzPort
	checkGRPC := true
	switch c.GetWakeupProbe().GetHttpGet().GetPort() {
	case 8080:
		probePort = httpPort
		checkGRPC = false
	case 80:
		probePort = grpcPort
	}
	timeout := 30 * time.Second
	if ts := c.GetWakeupProbe().GetTimeoutSeconds(); ts > 0 {
		timeout = time.Duration(ts) * time.Second
	}
	readyURL := fmt.Sprintf("http://127.0.0.1:%d%s", probePort, probePath)
	if err := waitActorReady(ctx, readyURL, grpcPort, checkGRPC, timeout, handle); err != nil {
		logSink.WriteBanner(fmt.Sprintf("=== kakt-actor ready-error %s/%s: %v ===", m.GetAtespace(), m.GetName(), err))
		handle.stop()
		return nil, fmt.Errorf("%w\nactor logs:\n%s", err, tailLines(logSink.String(), 30))
	}
	return handle, nil
}

// resolveActorCommand runs a container as a container runtime does: the image's stand-in (its imageMap entry) gives
// its filesystem, working directory and environment, and its command is the image's entrypoint unless the container
// sets its own command, which overrides it (with the container's args). One image can then serve Actors that run
// different commands, as one image does on the platform.
func resolveActorCommand(c *ateapipb.Container, imageMap map[string]ImageTarget) ([]string, string, map[string]string, []HostMountSpec, error) {
	if target, ok := resolveImageTargetMap(imageMap, c.GetImage()); ok {
		cmd := append([]string(nil), target.Command...)
		if own := c.GetCommand(); len(own) > 0 {
			if host, mapped := target.Commands[own[0]]; mapped {
				cmd = append(append([]string{host}, own[1:]...), c.GetArgs()...)
			}
		}
		if len(cmd) == 0 || strings.TrimSpace(cmd[0]) == "" {
			return nil, "", nil, nil, fmt.Errorf("imageMap entry for %q has no command", c.GetImage())
		}
		return cmd, target.Workdir, target.Env, append([]HostMountSpec(nil), target.Mounts...), nil
	}
	if len(c.GetCommand()) > 0 {
		cmd := append([]string(nil), c.GetCommand()...)
		cmd = append(cmd, c.GetArgs()...)
		return cmd, "", nil, nil, nil
	}
	return nil, "", nil, nil, fmt.Errorf("no imageMap entry for %q and no container command set", c.GetImage())
}

func waitActorReady(ctx context.Context, readyURL string, grpcPort int, checkGRPC bool, timeout time.Duration, h *actorProcHandle) error {
	deadline := time.Now().Add(timeout)
	client := &http.Client{Timeout: 2 * time.Second}
	readyOK := false
	grpcOK := !checkGRPC
	for time.Now().Before(deadline) {
		if !h.running() {
			return fmt.Errorf("actor exited before readiness check passed")
		}
		if !readyOK {
			req, _ := http.NewRequestWithContext(ctx, http.MethodGet, readyURL, nil)
			if resp, err := client.Do(req); err == nil {
				_ = resp.Body.Close()
				if resp.StatusCode >= 200 && resp.StatusCode < 400 {
					readyOK = true
				}
			}
		}
		if readyOK && !grpcOK {
			if conn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", grpcPort), 500*time.Millisecond); err == nil {
				_ = conn.Close()
				grpcOK = true
			}
		}
		if readyOK && grpcOK {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
	}
	return fmt.Errorf("timed out waiting for actor readiness (%s / gRPC :%d)", readyURL, grpcPort)
}

func (b *ateapiBridge) currentActorPolicy(atespace, name string) *ateapipb.EgressPolicy {
	b.mu.Lock()
	defer b.mu.Unlock()
	if rec, ok := b.actors[keyNSName(atespace, name)]; ok {
		return cloneEgressPolicy(rec.EgressPolicy)
	}
	return nil
}

func (b *ateapiBridge) actorControlHTTPHandler(atespace, actorName, actorUID string) http.Handler {
	h2cTransport := &http2.Transport{
		AllowHTTP: true,
		DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
			return (&net.Dialer{}).DialContext(ctx, network, addr)
		},
	}
	http1Transport := &http.Transport{}

	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		pol := b.currentActorPolicy(atespace, actorName)
		ctrlURL := b.sup.ControlVirtualURL
		u, _ := url.Parse(ctrlURL)
		matchHost := strings.ToLower(u.Hostname())
		matchPort := 80
		if p, pErr := strconv.Atoi(u.Port()); pErr == nil {
			matchPort = p
		}
		rule, allowed := matchEgressRule(pol, u.Scheme, matchHost, matchPort)
		if !allowed {
			http.Error(w, "egress blocked by Actor EgressPolicy", http.StatusForbidden)
			return
		}
		cloned := r.Clone(r.Context())
		cloned.RequestURI = ""
		targetOrigin, _ := url.Parse(b.sup.ControllerURL)
		cloned.URL.Scheme = targetOrigin.Scheme
		cloned.URL.Host = targetOrigin.Host
		cloned.Host = targetOrigin.Host
		b.applyEgressHeaderReplacements(r.Context(), atespace, actorName, actorUID, rule, cloned.Header)

		tr := http.RoundTripper(http1Transport)
		if r.ProtoMajor == 2 {
			tr = h2cTransport
		}
		resp, err := tr.RoundTrip(cloned)
		if err != nil {
			http.Error(w, err.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		copyHTTPResponse(w, resp)
	})
}

// startActorControlProxy runs a dedicated HTTP+h2c reverse proxy for an Actor's
// direct grpcio/http calls to runtimeDefaults.controlPlaneUrl, injecting ActorJwt per EgressPolicy.
func (b *ateapiBridge) startActorControlProxy(atespace, actorName, actorUID string) (int, *http.Server, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return 0, nil, err
	}
	port := ln.Addr().(*net.TCPAddr).Port
	handler := b.actorControlHTTPHandler(atespace, actorName, actorUID)

	h2s := &http2.Server{}
	srv := &http.Server{Handler: h2c.NewHandler(handler, h2s), ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	if ln6, err6 := net.Listen("tcp", fmt.Sprintf("[::1]:%d", port)); err6 == nil {
		go func() { _ = srv.Serve(ln6) }()
	}
	return port, srv, nil
}

// startActorEgressProxy runs an HTTP + HTTPS CONNECT MITM proxy obeying Actor EgressPolicy.
func (b *ateapiBridge) startActorEgressProxy(atespace, actorName, actorUID string) (string, *http.Server, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return "", nil, err
	}
	baseTransport := b.sup.upstreamHTTPTransport()
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/__kakt/aws-credentials" {
			b.handleActorAWSCredentials(w, r, atespace, actorName)
			return
		}
		if r.Method == http.MethodConnect {
			b.handleActorConnectMITM(w, r, atespace, actorName, actorUID, baseTransport)
			return
		}
		b.handleActorHTTPForward(w, r, atespace, actorName, actorUID, baseTransport)
	})
	srv := &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second}
	go func() { _ = srv.Serve(ln) }()
	return "http://" + ln.Addr().String(), srv, nil
}

// isEmulatorNPMRegistry reports whether host:port is the emulator's npm registry, the one Actors are given.
func (b *ateapiBridge) isEmulatorNPMRegistry(host string, port int) bool {
	return (host == "127.0.0.1" || host == "localhost") && b.sup.npmRegistry != nil && port == b.sup.npmRegistry.Port()
}

func (b *ateapiBridge) handleActorHTTPForward(w http.ResponseWriter, r *http.Request, atespace, actorName, actorUID string, baseTransport *http.Transport) {
	targetURL := r.URL
	scheme := strings.ToLower(targetURL.Scheme)
	if scheme == "" {
		scheme = "http"
	}
	host := strings.ToLower(targetURL.Hostname())
	portNum := defaultPortForScheme(scheme)
	if ps := targetURL.Port(); ps != "" {
		if p, err := strconv.Atoi(ps); err == nil {
			portNum = p
		}
	}

	npmBypass := scheme == "http" && b.isEmulatorNPMRegistry(host, portNum)
	cloned := r.Clone(r.Context())
	cloned.RequestURI = ""
	stripHopByHopHeaders(cloned.Header)
	if !npmBypass {
		pol := b.currentActorPolicy(atespace, actorName)
		rule, allowed := matchEgressRule(pol, scheme, host, portNum)
		if !allowed {
			http.Error(w, fmt.Sprintf("egress blocked by Actor EgressPolicy for %s://%s:%d", scheme, host, portNum), http.StatusForbidden)
			return
		}
		b.applyEgressHeaderReplacements(r.Context(), atespace, actorName, actorUID, rule, cloned.Header)
	}
	if linked, ok, lErr := b.linkedActorAddr(r.Context(), host, portNum); lErr != nil {
		http.Error(w, lErr.Error(), http.StatusBadGateway)
		return
	} else if ok {
		cloned.URL.Host = linked
	}

	resp, err := baseTransport.RoundTrip(cloned)
	if err != nil {
		http.Error(w, err.Error(), http.StatusBadGateway)
		return
	}
	defer resp.Body.Close()
	copyHTTPResponse(w, resp)
}

// LinkedActorDomain names Actors for one another (Kamarkat ADR-106 §4a): an
// Actor reaches another Actor's declared port at <name>.<atespace>.<domain>,
// only where its EgressPolicy allows that hostname and port. The platform
// routes it, resuming the target, so the caller holds no credential.
const LinkedActorDomain = "actors.kakt.internal"

// linkedActorAddr is the host address serving host:port when host names an
// Actor; ok is false for any other host.
func (b *ateapiBridge) linkedActorAddr(ctx context.Context, host string, port int) (string, bool, error) {
	rest, isActor := strings.CutSuffix(host, "."+LinkedActorDomain)
	if !isActor {
		return "", false, nil
	}
	name, atespace, hasDot := strings.Cut(rest, ".")
	if !hasDot || name == "" || atespace == "" || strings.Contains(atespace, ".") {
		return "", false, fmt.Errorf("%s is not <actor>.<atespace>.%s", host, LinkedActorDomain)
	}
	proc, err := b.resumeRunning(ctx, atespace, name)
	if err != nil {
		return "", false, fmt.Errorf("resuming linked Actor %s/%s: %w", atespace, name, err)
	}
	hostPort, err := proc.hostPort(port)
	if err != nil {
		return "", false, fmt.Errorf("linked Actor %s/%s: %w", atespace, name, err)
	}
	return net.JoinHostPort("127.0.0.1", strconv.Itoa(hostPort)), true, nil
}

func (b *ateapiBridge) handleActorConnectMITM(w http.ResponseWriter, r *http.Request, atespace, actorName, actorUID string, baseTransport *http.Transport) {
	host, portStr, err := net.SplitHostPort(r.Host)
	if err != nil {
		host = r.Host
		portStr = "443"
	}
	portNum, _ := strconv.Atoi(portStr)
	if portNum <= 0 {
		portNum = 443
	}

	// The emulator's own npm registry, which every Actor is given as npm_config_registry: reached as on the forward path,
	// with no policy rule, also when a client tunnels plain HTTP through CONNECT (Node's fetch, and so corepack, does).
	if b.isEmulatorNPMRegistry(strings.ToLower(host), portNum) {
		tunnelConnect(w, net.JoinHostPort(host, strconv.Itoa(portNum)))
		return
	}

	pol := b.currentActorPolicy(atespace, actorName)
	// A CONNECT request arrives for https:// or for gRPC/HTTP clients tunneling cleartext HTTP (h2c) via HTTP_PROXY.
	rule, allowed := matchEgressRule(pol, "https", strings.ToLower(host), portNum)
	matchedHTTPCleartext := false
	if !allowed {
		rule, allowed = matchEgressRule(pol, "http", strings.ToLower(host), portNum)
		matchedHTTPCleartext = allowed
	}
	if !allowed {
		http.Error(w, fmt.Sprintf("egress CONNECT blocked by Actor EgressPolicy for %s:%d", host, portNum), http.StatusForbidden)
		return
	}
	if linked, ok, lErr := b.linkedActorAddr(r.Context(), strings.ToLower(host), portNum); lErr != nil {
		http.Error(w, lErr.Error(), http.StatusBadGateway)
		return
	} else if ok {
		tunnelConnect(w, linked)
		return
	}

	// If no header replacements are attached (or non-HTTP tunnel), raw tunnel works cleanly,
	// except for emulator S3 targets which require per-Actor scoped credential re-signing.
	isEmulatorS3 := b.sup != nil && b.sup.s3 != nil && portNum == b.sup.s3.Port && (strings.EqualFold(host, "localhost") || host == "127.0.0.1")
	effects := egressRuleEffects(rule)
	if !matchedHTTPCleartext && !isEmulatorS3 && (effects == nil || len(effects.GetReplaceHeaders()) == 0) {
		tunnelConnect(w, net.JoinHostPort(host, strconv.Itoa(portNum)))
		return
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		http.Error(w, "hijacking not supported", http.StatusInternalServerError)
		return
	}
	clientConn, _, err := hj.Hijack()
	if err != nil {
		return
	}
	_, _ = clientConn.Write([]byte("HTTP/1.1 200 Connection Established\r\n\r\n"))

	if matchedHTTPCleartext {
		if portNum == b.sup.ctrlVirtualPort {
			h2s := &http2.Server{}
			_ = (&http.Server{
				Handler:           h2c.NewHandler(b.actorControlHTTPHandler(atespace, actorName, actorUID), h2s),
				ReadHeaderTimeout: 10 * time.Second,
			}).Serve(singleConnListener(clientConn))
			return
		}
		h2cTransport := &http2.Transport{
			AllowHTTP: true,
			DialTLSContext: func(ctx context.Context, network, addr string, _ *tls.Config) (net.Conn, error) {
				return (&net.Dialer{}).DialContext(ctx, network, addr)
			},
		}
		clearHandler := http.HandlerFunc(func(mw http.ResponseWriter, mr *http.Request) {
			cloned := mr.Clone(mr.Context())
			cloned.RequestURI = ""
			cloned.URL.Scheme = "http"
			cloned.URL.Host = net.JoinHostPort(host, strconv.Itoa(portNum))
			if cloned.Host == "" {
				cloned.Host = host
			}
			b.applyEgressHeaderReplacements(mr.Context(), atespace, actorName, actorUID, rule, cloned.Header)
			var tr http.RoundTripper = baseTransport
			if mr.ProtoMajor == 2 {
				tr = h2cTransport
			}
			resp, rErr := tr.RoundTrip(cloned)
			if rErr != nil {
				http.Error(mw, rErr.Error(), http.StatusBadGateway)
				return
			}
			defer resp.Body.Close()
			copyHTTPResponse(mw, resp)
		})
		_ = (&http.Server{Handler: h2c.NewHandler(clearHandler, &http2.Server{}), ReadHeaderTimeout: 10 * time.Second}).Serve(singleConnListener(clientConn))
		return
	}

	leafCert, err := b.sup.pki.IssueHostCert(host)
	if err != nil {
		_ = clientConn.Close()
		return
	}
	tlsConn := tls.Server(clientConn, &tls.Config{
		Certificates: []tls.Certificate{leafCert},
		MinVersion:   tls.VersionTLS12,
	})
	if err := tlsConn.HandshakeContext(r.Context()); err != nil {
		_ = tlsConn.Close()
		return
	}

	mitmHandler := http.HandlerFunc(func(mw http.ResponseWriter, mr *http.Request) {
		cloned := mr.Clone(mr.Context())
		cloned.RequestURI = ""
		cloned.URL.Scheme = "https"
		cloned.URL.Host = net.JoinHostPort(host, strconv.Itoa(portNum))
		if cloned.Host == "" {
			cloned.Host = host
		}
		b.applyEgressHeaderReplacements(mr.Context(), atespace, actorName, actorUID, rule, cloned.Header)
		if isEmulatorS3 && (cloned.Header.Get("X-Amz-Security-Token") != "" || strings.Contains(cloned.Header.Get("Authorization"), "Credential=kakt-actor-s3-")) {
			if !b.authorizeAndResignActorS3Request(mw, cloned, atespace, actorName) {
				return
			}
		}
		resp, rErr := baseTransport.RoundTrip(cloned)
		if rErr != nil {
			http.Error(mw, rErr.Error(), http.StatusBadGateway)
			return
		}
		defer resp.Body.Close()
		copyHTTPResponse(mw, resp)
	})
	_ = (&http.Server{Handler: mitmHandler, ReadHeaderTimeout: 10 * time.Second}).Serve(singleConnListener(tlsConn))
}

func (b *ateapiBridge) applyEgressHeaderReplacements(ctx context.Context, atespace, actorName, actorUID string, rule *ateapipb.EgressRule, hdr http.Header) {
	if rule == nil || hdr == nil {
		return
	}
	effects := egressRuleEffects(rule)
	if effects == nil {
		return
	}
	for _, rep := range effects.GetReplaceHeaders() {
		name := rep.GetHeader()
		if name == "" || hdr.Get(name) == "" {
			// Substrate replaces only an existing placeholder header; never injects absent headers.
			continue
		}
		var secretVal string
		if aj := rep.GetActorJwt(); aj != nil {
			expSec := int64(300)
			if aj.GetExpirationSeconds() > 0 {
				expSec = aj.GetExpirationSeconds()
			}
			if tok, _, err := b.sup.MintActorJWT(atespace, actorName, actorUID, aj.GetAudiences(), expSec); err == nil {
				secretVal = tok
			}
		} else if uri := rep.GetCredentialUri(); uri != "" {
			if val, err := b.sup.ResolveCredentialURI(ctx, uri); err == nil {
				secretVal = val
			}
		}
		if secretVal != "" {
			hdr.Set(name, rep.GetPrefix()+secretVal)
		}
	}
}

func matchEgressRule(pol *ateapipb.EgressPolicy, scheme, host string, port int) (*ateapipb.EgressRule, bool) {
	if pol == nil {
		return nil, false
	}
	var best *ateapipb.EgressRule
	bestScore := -1
	for _, r := range pol.GetRules() {
		var rScheme string
		var hostnames []string
		var ports []int32
		if h := r.GetHttps(); h != nil {
			rScheme, hostnames, ports = "https", h.GetHostnames(), h.GetPorts().GetNumbers()
		} else if h := r.GetHttp(); h != nil {
			rScheme, hostnames, ports = "http", h.GetHostnames(), h.GetPorts().GetNumbers()
		} else {
			continue
		}
		if scheme != "" && rScheme != scheme {
			continue
		}
		hostMatched, exactHost := matchRuleHostnames(hostnames, host, len(ports) > 0)
		if !hostMatched {
			continue
		}
		portMatched, exactPort := matchRulePorts(ports, port)
		if !portMatched {
			continue
		}
		score := 0
		if exactHost {
			score += 2
		}
		if exactPort {
			score += 1
		}
		if score > bestScore {
			bestScore = score
			best = r
		}
	}
	return best, best != nil
}

func matchRuleHostnames(patterns []string, host string, allowLoopbackAlias bool) (matched, exact bool) {
	isLoopbackIP := host == "127.0.0.1" || host == "::1" || host == "[::1]"
	for _, p := range patterns {
		lp := strings.ToLower(strings.TrimSpace(p))
		if lp == host {
			return true, true
		}
		if allowLoopbackAlias && lp == "localhost" && isLoopbackIP {
			return true, true
		}
		if strings.HasPrefix(lp, "*.") && strings.HasSuffix(host, lp[1:]) && len(host) > len(lp)-1 {
			matched = true
		}
	}
	return matched, false
}

func matchRulePorts(nums []int32, port int) (matched, exact bool) {
	if len(nums) == 0 {
		return true, false
	}
	for _, n := range nums {
		if int(n) == port {
			return true, true
		}
	}
	return false, false
}

// --- atenet-router gRPC proxy ---

func (b *ateapiBridge) serveRouter() grpc.StreamHandler {
	return func(_ any, serverStream grpc.ServerStream) error {
		fullMethod, ok := grpc.MethodFromServerStream(serverStream)
		if !ok {
			return status.Error(codes.Internal, "missing gRPC method name")
		}
		inMD, _ := metadata.FromIncomingContext(serverStream.Context())
		targets := inMD.Get("ate-target-actor")
		if len(targets) == 0 || targets[0] == "" {
			return status.Error(codes.InvalidArgument, "missing ate-target-actor metadata")
		}
		atespace, actorName, hasSlash := strings.Cut(targets[0], "/")
		if !hasSlash || atespace == "" || actorName == "" {
			return status.Errorf(codes.InvalidArgument, "invalid ate-target-actor %q", targets[0])
		}

		proc, err := b.resumeRunning(serverStream.Context(), atespace, actorName)
		if err != nil {
			return err
		}
		grpcPort := proc.grpcPort
		if grpcPort <= 0 {
			return status.Errorf(codes.Unavailable, "actor %s/%s has no active gRPC port", atespace, actorName)
		}

		cc, err := grpc.NewClient(
			fmt.Sprintf("127.0.0.1:%d", grpcPort),
			grpc.WithTransportCredentials(insecure.NewCredentials()),
			grpc.WithDefaultCallOptions(
				grpc.ForceCodec(rawBytesCodec{}),
				grpc.MaxCallRecvMsgSize(kagentGRPCMaxMessageBytes),
				grpc.MaxCallSendMsgSize(kagentGRPCMaxMessageBytes),
			),
		)
		if err != nil {
			return status.Errorf(codes.Unavailable, "dialing actor %s/%s: %v", atespace, actorName, err)
		}
		defer cc.Close()

		outMD := metadata.MD{}
		for k, vs := range inMD {
			switch strings.ToLower(k) {
			case "ate-target-actor", ":authority", "content-type":
			default:
				outMD[k] = append([]string(nil), vs...)
			}
		}
		outCtx, cancel := context.WithCancel(metadata.NewOutgoingContext(serverStream.Context(), outMD))
		defer cancel()

		clientStream, err := cc.NewStream(outCtx, &grpc.StreamDesc{ServerStreams: true, ClientStreams: true}, fullMethod, grpc.CallContentSubtype("raw"))
		if err != nil {
			return err
		}

		s2cErr := make(chan error, 1)
		c2sErr := make(chan error, 1)
		go func() {
			var payload []byte
			for {
				if err := serverStream.RecvMsg(&payload); err != nil {
					if err == io.EOF {
						_ = clientStream.CloseSend()
						c2sErr <- nil
						return
					}
					c2sErr <- err
					return
				}
				if err := clientStream.SendMsg(payload); err != nil {
					c2sErr <- err
					return
				}
			}
		}()
		go func() {
			hdrSent := false
			var payload []byte
			for {
				if err := clientStream.RecvMsg(&payload); err != nil {
					if !hdrSent {
						if md, mErr := clientStream.Header(); mErr == nil && len(md) > 0 {
							_ = serverStream.SendHeader(md)
						}
					}
					if err == io.EOF {
						if tr := clientStream.Trailer(); len(tr) > 0 {
							serverStream.SetTrailer(tr)
						}
						s2cErr <- nil
						return
					}
					if tr := clientStream.Trailer(); len(tr) > 0 {
						serverStream.SetTrailer(tr)
					}
					s2cErr <- err
					return
				}
				if !hdrSent {
					if md, mErr := clientStream.Header(); mErr == nil && len(md) > 0 {
						_ = serverStream.SendHeader(md)
					}
					hdrSent = true
				}
				if err := serverStream.SendMsg(payload); err != nil {
					s2cErr <- err
					return
				}
			}
		}()

		for i := 0; i < 2; i++ {
			select {
			case err := <-s2cErr:
				if err != nil {
					return err
				}
				cancel()
			case err := <-c2sErr:
				if err != nil {
					return err
				}
			}
		}
		return nil
	}
}

// ResolveCredentialURI reads a Kubernetes Secret referenced by `ate-secret://k8s.io/default/<ns>/<secret>/<key>`.
func (s *KagentSupervisor) ResolveCredentialURI(ctx context.Context, uri string) (string, error) {
	u, err := url.Parse(uri)
	if err != nil || u.Scheme != "ate-secret" || u.Host != "k8s.io" {
		return "", fmt.Errorf("unsupported credential URI %q", uri)
	}
	parts := strings.Split(strings.TrimPrefix(u.Path, "/"), "/")
	if len(parts) != 4 || parts[0] != "default" {
		return "", fmt.Errorf("invalid k8s credential URI %q", uri)
	}
	sec, err := s.clientset.CoreV1().Secrets(parts[1]).Get(ctx, parts[2], metav1.GetOptions{})
	if err != nil {
		return "", err
	}
	if b, ok := sec.Data[parts[3]]; ok {
		return string(b), nil
	}
	if v, ok := sec.StringData[parts[3]]; ok {
		return v, nil
	}
	return "", fmt.Errorf("key %q missing in secret %s/%s", parts[3], parts[1], parts[2])
}

func egressRuleEffects(rule *ateapipb.EgressRule) *ateapipb.HttpRuleEffects {
	if rule == nil {
		return nil
	}
	if h := rule.GetHttps(); h != nil {
		return h.GetEffects()
	}
	if h := rule.GetHttp(); h != nil {
		return h.GetEffects()
	}
	return nil
}

func (s *KagentSupervisor) StartAteServers(ctx context.Context, usedPorts map[int]bool) (ateAddr string, routerURL string, err error) {
	atePort, err := FindAvailablePort(s.preferredPorts.AteAPI, usedPorts, os.Stderr)
	if err != nil {
		return "", "", err
	}
	usedPorts[atePort] = true
	s.allocatedPorts.AteAPI = atePort
	routerPort, err := FindAvailablePort(s.preferredPorts.Router, usedPorts, os.Stderr)
	if err != nil {
		return "", "", err
	}
	usedPorts[routerPort] = true
	s.allocatedPorts.Router = routerPort

	serverCert, err := tls.X509KeyPair(s.pki.ServerCertPEM, s.pki.ServerKeyPEM)
	if err != nil {
		return "", "", err
	}
	tlsCreds := credentials.NewTLS(&tls.Config{
		Certificates: []tls.Certificate{serverCert},
		MinVersion:   tls.VersionTLS12,
	})

	ateLn, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", atePort))
	if err != nil {
		return "", "", err
	}
	ateSrv := grpc.NewServer(
		grpc.Creds(tlsCreds),
		grpc.MaxRecvMsgSize(kagentGRPCMaxMessageBytes),
		grpc.MaxSendMsgSize(kagentGRPCMaxMessageBytes),
	)
	ateapipb.RegisterControlServer(ateSrv, s.bridge)
	go func() { _ = ateSrv.Serve(ateLn) }()

	routerLn, err := net.Listen("tcp", fmt.Sprintf("127.0.0.1:%d", routerPort))
	if err != nil {
		ateSrv.Stop()
		return "", "", err
	}
	caPool := x509.NewCertPool()
	caPool.AppendCertsFromPEM(s.pki.CACertPEM)
	routerTLSConfig := &tls.Config{
		Certificates: []tls.Certificate{serverCert},
		ClientCAs:    caPool,
		ClientAuth:   tls.VerifyClientCertIfGiven,
		MinVersion:   tls.VersionTLS12,
		NextProtos:   []string{"h2", "http/1.1"},
	}
	routerSrv := grpc.NewServer(
		grpc.MaxRecvMsgSize(kagentGRPCMaxMessageBytes),
		grpc.MaxSendMsgSize(kagentGRPCMaxMessageBytes),
		grpc.ForceServerCodec(rawBytesCodec{}),
		grpc.UnknownServiceHandler(s.bridge.serveRouter()),
	)
	routerHTTPSrv := &http.Server{
		Handler: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.ProtoMajor == 2 && strings.HasPrefix(strings.ToLower(r.Header.Get("Content-Type")), "application/grpc") {
				routerSrv.ServeHTTP(w, r)
				return
			}
			s.bridge.serveRouterHTTP(w, r)
		}),
		ReadHeaderTimeout: 10 * time.Second,
	}
	go func() { _ = routerHTTPSrv.Serve(tls.NewListener(routerLn, routerTLSConfig)) }()

	s.grpcServers = append(s.grpcServers, ateSrv, routerSrv)
	s.httpServers = append(s.httpServers, routerHTTPSrv)
	_ = ctx
	return ateLn.Addr().String(), "https://" + routerLn.Addr().String(), nil
}

func (b *ateapiBridge) serveRouterHTTP(w http.ResponseWriter, r *http.Request) {
	target := strings.TrimSpace(r.Header.Get("ate-target-actor"))
	if target == "" {
		http.Error(w, "missing ate-target-actor header", http.StatusBadRequest)
		return
	}
	atespace, actorName, hasSlash := strings.Cut(target, "/")
	if !hasSlash || atespace == "" || actorName == "" {
		http.Error(w, fmt.Sprintf("invalid ate-target-actor %q", target), http.StatusBadRequest)
		return
	}

	// Enforce ingress allowlist before ResumeActor so unauthorized callers never wake a suspended Actor.
	if statusCode, authErr := b.authorizeRouterCaller(r); authErr != nil {
		http.Error(w, authErr.Error(), statusCode)
		return
	}

	// The port to reach on the Actor (the substrate ingress's X-Ate-Target-Port), its gRPC port when unnamed.
	wanted := 80
	if raw := strings.TrimSpace(r.Header.Get("x-ate-target-port")); raw != "" {
		p, perr := strconv.Atoi(raw)
		if perr != nil {
			http.Error(w, fmt.Sprintf("x-ate-target-port %q is not a port", raw), http.StatusBadRequest)
			return
		}
		wanted = p
	}

	proc, err := b.resumeRunning(r.Context(), atespace, actorName)
	if err != nil {
		st := status.Convert(err)
		switch st.Code() {
		case codes.NotFound:
			http.Error(w, st.Message(), http.StatusNotFound)
		case codes.InvalidArgument:
			http.Error(w, st.Message(), http.StatusBadRequest)
		default:
			http.Error(w, st.Message(), http.StatusBadGateway)
		}
		return
	}
	targetPort, perr := proc.hostPort(wanted)
	if perr != nil {
		http.Error(w, fmt.Sprintf("actor %s/%s: %v", atespace, actorName, perr), http.StatusServiceUnavailable)
		return
	}

	if isWebSocketUpgradeRequest(r) {
		b.proxyRouterWebSocket(w, r, targetPort)
		return
	}

	targetURL := &url.URL{
		Scheme: "http",
		Host:   fmt.Sprintf("127.0.0.1:%d", targetPort),
	}
	proxy := &httputil.ReverseProxy{
		Director: func(outReq *http.Request) {
			outReq.URL.Scheme = targetURL.Scheme
			outReq.URL.Host = targetURL.Host
			outReq.Header.Del("ate-target-actor")
			outReq.Header.Del("x-ate-target-port")
		},
		FlushInterval: -1,
		ErrorHandler: func(rw http.ResponseWriter, _ *http.Request, pErr error) {
			http.Error(rw, fmt.Sprintf("actor upstream error: %v", pErr), http.StatusBadGateway)
		},
	}
	proxy.ServeHTTP(w, r)
}

func (b *ateapiBridge) authorizeRouterCaller(r *http.Request) (int, error) {
	allowed := b.sup.cfg.Kagent.IngressAllowedSPIFFEIDs
	if len(allowed) == 0 {
		ns := b.sup.Namespace
		if ns == "" {
			ns = "default"
		}
		allowed = []string{fmt.Sprintf("spiffe://cluster.local/ns/%s/sa/kagent-caller", ns)}
	}
	isAllowed := func(spiffeID string) bool {
		for _, a := range allowed {
			if strings.TrimSpace(a) == spiffeID {
				return true
			}
		}
		return false
	}

	if r.TLS != nil && len(r.TLS.VerifiedChains) > 0 && len(r.TLS.PeerCertificates) > 0 {
		for _, u := range r.TLS.PeerCertificates[0].URIs {
			if u != nil && u.Scheme == "spiffe" && isAllowed(u.String()) {
				return 0, nil
			}
		}
		return http.StatusForbidden, fmt.Errorf("caller certificate SPIFFE ID is not in ingress allowlist")
	}

	authz := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(authz) < 7 || !strings.EqualFold(authz[:7], "bearer ") {
		return http.StatusUnauthorized, fmt.Errorf("missing caller credentials")
	}
	token := strings.TrimSpace(authz[7:])
	if token == "" {
		return http.StatusUnauthorized, fmt.Errorf("empty bearer token")
	}

	if b.sup.CallerTokenFile != "" {
		if raw, err := os.ReadFile(b.sup.CallerTokenFile); err == nil {
			callerTok := strings.TrimSpace(string(raw))
			if callerTok != "" && subtle.ConstantTimeCompare([]byte(token), []byte(callerTok)) == 1 {
				ns := b.sup.Namespace
				if ns == "" {
					ns = "default"
				}
				spiffeID := fmt.Sprintf("spiffe://cluster.local/ns/%s/sa/kagent-caller", ns)
				if isAllowed(spiffeID) {
					return 0, nil
				}
				return http.StatusForbidden, fmt.Errorf("caller %s is not in ingress allowlist", spiffeID)
			}
		}
	}

	if b.sup.clientset != nil {
		tr, err := b.sup.clientset.AuthenticationV1().TokenReviews().Create(r.Context(), &authenticationv1.TokenReview{
			Spec: authenticationv1.TokenReviewSpec{Token: token},
		}, metav1.CreateOptions{})
		if err != nil {
			return http.StatusUnauthorized, fmt.Errorf("token review failed: %v", err)
		}
		if !tr.Status.Authenticated {
			return http.StatusUnauthorized, fmt.Errorf("invalid bearer token")
		}
		if strings.HasPrefix(tr.Status.User.Username, "system:serviceaccount:") {
			rest := strings.TrimPrefix(tr.Status.User.Username, "system:serviceaccount:")
			saNS, saName, ok := strings.Cut(rest, ":")
			if ok && saNS != "" && saName != "" {
				spiffeID := fmt.Sprintf("spiffe://cluster.local/ns/%s/sa/%s", saNS, saName)
				if isAllowed(spiffeID) {
					return 0, nil
				}
				return http.StatusForbidden, fmt.Errorf("caller %s is not in ingress allowlist", spiffeID)
			}
		}
		return http.StatusForbidden, fmt.Errorf("caller %q is not in ingress allowlist", tr.Status.User.Username)
	}

	return http.StatusUnauthorized, fmt.Errorf("invalid caller credentials")
}

func isWebSocketUpgradeRequest(r *http.Request) bool {
	if !strings.EqualFold(strings.TrimSpace(r.Header.Get("Upgrade")), "websocket") {
		return false
	}
	for _, v := range r.Header.Values("Connection") {
		for _, tok := range strings.Split(v, ",") {
			if strings.EqualFold(strings.TrimSpace(tok), "upgrade") {
				return true
			}
		}
	}
	return false
}

func (b *ateapiBridge) proxyRouterWebSocket(w http.ResponseWriter, r *http.Request, targetPort int) {
	backendConn, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", targetPort), 5*time.Second)
	if err != nil {
		http.Error(w, fmt.Sprintf("dialing actor websocket port %d: %v", targetPort, err), http.StatusBadGateway)
		return
	}

	hj, ok := w.(http.Hijacker)
	if !ok {
		_ = backendConn.Close()
		http.Error(w, "websocket hijack unsupported", http.StatusInternalServerError)
		return
	}
	clientConn, bufrw, err := hj.Hijack()
	if err != nil {
		_ = backendConn.Close()
		http.Error(w, fmt.Sprintf("hijacking connection: %v", err), http.StatusInternalServerError)
		return
	}
	defer clientConn.Close()
	defer backendConn.Close()

	// Clear any inherited deadlines so long-lived WebSocket sessions remain open while both ends do.
	_ = clientConn.SetDeadline(time.Time{})
	_ = backendConn.SetDeadline(time.Time{})

	outReq := r.Clone(context.Background())
	outReq.Header.Del("ate-target-actor")
	outReq.Header.Del("x-ate-target-port")
	outReq.RequestURI = ""
	if err := outReq.Write(backendConn); err != nil {
		return
	}
	if bufrw != nil && bufrw.Reader.Buffered() > 0 {
		if _, err := io.CopyN(backendConn, bufrw.Reader, int64(bufrw.Reader.Buffered())); err != nil {
			return
		}
	}

	errCh := make(chan error, 2)
	go func() {
		_, cpErr := io.Copy(backendConn, clientConn)
		if tc, ok := backendConn.(*net.TCPConn); ok {
			_ = tc.CloseWrite()
		}
		errCh <- cpErr
	}()
	go func() {
		_, cpErr := io.Copy(clientConn, backendConn)
		errCh <- cpErr
	}()
	<-errCh
}

// Helper conversions & utilities

func compiledTemplatePolicyToActorPolicy(atespace string, tpl *ateapipb.EgressPolicyTemplate) *ateapipb.EgressPolicy {
	if tpl == nil {
		return nil
	}
	return &ateapipb.EgressPolicy{
		Metadata: &ateapipb.ResourceMetadata{Atespace: atespace, Name: "default"},
		Rules:    cloneEgressRules(tpl.GetRules()),
	}
}

func isAgentConditionTrue(ag *unstructured.Unstructured, condType string) bool {
	conds, found, _ := unstructured.NestedSlice(ag.Object, "status", "conditions")
	if !found {
		return false
	}
	for _, raw := range conds {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if t, _ := m["type"].(string); t == condType {
			s, _ := m["status"].(string)
			return strings.EqualFold(s, "True")
		}
	}
	return false
}

func matchesActorTemplateAgent(actorTemplateName, agentHint string, ag *unstructured.Unstructured) bool {
	if agentHint != "" {
		return ag.GetName() == agentHint
	}
	tplName, _, _ := unstructured.NestedString(ag.Object, "spec", "template", "ref", "name")
	if actorTemplateName == tplName ||
		(tplName != "" && strings.HasPrefix(actorTemplateName, tplName+"-")) ||
		strings.HasPrefix(actorTemplateName, ag.GetName()+"-") {
		return true
	}
	// kagent truncates long names before appending "-<hash>".
	if idx := strings.LastIndex(actorTemplateName, "-"); idx > 0 {
		prefix := actorTemplateName[:idx]
		if len(prefix) >= 16 && (strings.HasPrefix(ag.GetName(), prefix) || (tplName != "" && strings.HasPrefix(tplName, prefix))) {
			return true
		}
	}
	return false
}

func (b *ateapiBridge) appendAgentEgressRules(ctx context.Context, atespace string, tplProto *ateapipb.ActorTemplate, out *ateapipb.EgressPolicy) {
	if b.sup == nil || b.sup.k8sClient == nil || b.sup.Namespace == "" || tplProto == nil || out == nil {
		return
	}
	k8sNS := b.sup.Namespace
	actorTemplateName := tplProto.GetMetadata().GetName()
	agentHint := extractAgentNameFromActorTemplate(tplProto)

	agents := &unstructured.UnstructuredList{}
	agents.SetGroupVersionKind(schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "AgentList"})
	if err := b.sup.k8sClient.List(ctx, agents, client.InNamespace(k8sNS)); err != nil {
		return
	}
	var matched *unstructured.Unstructured
	for i := range agents.Items {
		ag := &agents.Items[i]
		if matchesActorTemplateAgent(actorTemplateName, agentHint, ag) {
			matched = ag
			break
		}
	}
	if matched == nil || !isAgentConditionTrue(matched, "EgressPoliciesApplied") {
		return
	}
	refs, found, _ := unstructured.NestedSlice(matched.Object, "spec", "egressPolicyRefs")
	if !found {
		return
	}
	for _, rawRef := range refs {
		refMap, ok := rawRef.(map[string]any)
		if !ok {
			continue
		}
		refName, _ := refMap["name"].(string)
		if strings.TrimSpace(refName) == "" {
			continue
		}
		ep := &unstructured.Unstructured{}
		ep.SetGroupVersionKind(schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "EgressPolicy"})
		if err := b.sup.k8sClient.Get(ctx, client.ObjectKey{Namespace: k8sNS, Name: refName}, ep); err != nil {
			continue
		}
		dests, dFound, _ := unstructured.NestedSlice(ep.Object, "spec", "destinations")
		if !dFound {
			continue
		}
		for _, rawDest := range dests {
			dm, ok := rawDest.(map[string]any)
			if !ok {
				continue
			}
			if rule := destinationToEgressRule(atespace, k8sNS, dm); rule != nil {
				out.Rules = append(out.Rules, rule)
			}
		}
	}
}

func destinationToEgressRule(atespace, k8sNS string, dm map[string]any) *ateapipb.EgressRule {
	origin, _ := dm["origin"].(string)
	u, err := url.Parse(strings.TrimSpace(origin))
	if err != nil || u.Hostname() == "" {
		return nil
	}
	scheme := strings.ToLower(u.Scheme)
	if scheme != "http" && scheme != "https" {
		return nil
	}
	host := strings.ToLower(u.Hostname())
	port := defaultPortForScheme(scheme)
	if ps := u.Port(); ps != "" {
		if p, pErr := strconv.Atoi(ps); pErr == nil && p > 0 {
			port = p
		}
	}
	var effects *ateapipb.HttpRuleEffects
	if authMap, ok := dm["authentication"].(map[string]any); ok {
		header, _ := authMap["header"].(string)
		prefix, _ := authMap["prefix"].(string)
		var rh *ateapipb.CredentialHeader
		if jwtMap, ok := authMap["actorJwt"].(map[string]any); ok && header != "" {
			var auds []string
			if rawAuds, ok := jwtMap["audiences"].([]any); ok {
				for _, a := range rawAuds {
					if s, ok := a.(string); ok && s != "" {
						auds = append(auds, s)
					}
				}
			}
			var expSec int64 = 900
			if v, ok := jwtMap["expirationSeconds"].(int64); ok && v > 0 {
				expSec = v
			} else if v, ok := jwtMap["expirationSeconds"].(float64); ok && v > 0 {
				expSec = int64(v)
			}
			rh = &ateapipb.CredentialHeader{
				Header: header,
				Prefix: prefix,
				ActorJwt: &ateapipb.ActorJwtSource{
					Audiences:         auds,
					ExpirationSeconds: expSec,
				},
			}
		} else if secMap, ok := authMap["secretKeyRef"].(map[string]any); ok && header != "" {
			secName, _ := secMap["name"].(string)
			secKey, _ := secMap["key"].(string)
			if secName != "" && secKey != "" {
				rh = &ateapipb.CredentialHeader{
					Header:        header,
					Prefix:        prefix,
					CredentialUri: fmt.Sprintf("ate-secret://k8s.io/%s/%s/%s/%s", atespace, k8sNS, secName, secKey),
				}
			}
		}
		if rh != nil {
			effects = &ateapipb.HttpRuleEffects{ReplaceHeaders: []*ateapipb.CredentialHeader{rh}}
		}
	}
	ports := &ateapipb.Ports{Numbers: []int32{int32(port)}}
	if scheme == "https" {
		return &ateapipb.EgressRule{
			Https: &ateapipb.HttpsRule{
				Hostnames: []string{host},
				Ports:     ports,
				Effects:   effects,
			},
		}
	}
	return &ateapipb.EgressRule{
		Http: &ateapipb.HttpRule{
			Hostnames: []string{host},
			Ports:     ports,
			Effects:   effects,
		},
	}
}

func cloneActorTemplate(t *ateapipb.ActorTemplate) *ateapipb.ActorTemplate {
	if t == nil {
		return nil
	}
	raw, _ := protojson.Marshal(t)
	var out ateapipb.ActorTemplate
	_ = protojson.Unmarshal(raw, &out)
	return &out
}

func cloneActor(a *ateapipb.Actor) *ateapipb.Actor {
	if a == nil {
		return nil
	}
	raw, _ := protojson.Marshal(a)
	var out ateapipb.Actor
	_ = protojson.Unmarshal(raw, &out)
	return &out
}

func cloneActorRecordMeta(r *ateActorRecord) *ateActorRecord {
	return &ateActorRecord{
		Proto:        cloneActor(r.Proto),
		EgressPolicy: cloneEgressPolicy(r.EgressPolicy),
		RootfsDir:    r.RootfsDir,
	}
}

func cloneEgressPolicy(p *ateapipb.EgressPolicy) *ateapipb.EgressPolicy {
	if p == nil {
		return nil
	}
	raw, _ := protojson.Marshal(p)
	var out ateapipb.EgressPolicy
	_ = protojson.Unmarshal(raw, &out)
	return &out
}

func cloneEgressRules(rules []*ateapipb.EgressRule) []*ateapipb.EgressRule {
	if len(rules) == 0 {
		return nil
	}
	p := &ateapipb.EgressPolicy{Rules: rules}
	return cloneEgressPolicy(p).GetRules()
}

func shortDigest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:8])
}

func defaultPortForScheme(scheme string) int {
	if scheme == "https" {
		return 443
	}
	return 80
}

func stripHopByHopHeaders(h http.Header) {
	for _, k := range []string{"Connection", "Proxy-Connection", "Keep-Alive", "Proxy-Authenticate", "Proxy-Authorization", "Te", "Trailers", "Transfer-Encoding", "Upgrade"} {
		h.Del(k)
	}
}

func copyHTTPResponse(w http.ResponseWriter, resp *http.Response) {
	for k, vs := range resp.Header {
		for _, v := range vs {
			w.Header().Add(k, v)
		}
	}
	for k, vs := range resp.Trailer {
		w.Header().Add("Trailer", k)
		_ = vs
	}
	w.WriteHeader(resp.StatusCode)
	fl, canFlush := w.(http.Flusher)
	if canFlush {
		buf := make([]byte, 32*1024)
		for {
			n, err := resp.Body.Read(buf)
			if n > 0 {
				_, _ = w.Write(buf[:n])
				fl.Flush()
			}
			if err != nil {
				break
			}
		}
	} else {
		_, _ = io.Copy(w, resp.Body)
	}
	for k, vs := range resp.Trailer {
		for _, v := range vs {
			w.Header().Add(http.TrailerPrefix+k, v)
		}
	}
}

type oneConnListener struct {
	net.Conn
	ch chan net.Conn
}

func singleConnListener(c net.Conn) net.Listener {
	ch := make(chan net.Conn, 1)
	ch <- c
	close(ch)
	return &oneConnListener{Conn: c, ch: ch}
}

func (l *oneConnListener) Accept() (net.Conn, error) {
	c, ok := <-l.ch
	if !ok {
		return nil, net.ErrClosed
	}
	return c, nil
}
func (l *oneConnListener) Close() error   { return nil }
func (l *oneConnListener) Addr() net.Addr { return l.Conn.LocalAddr() }

func tailLines(s string, maxLines int) string {
	var lines []string
	sc := bufio.NewScanner(strings.NewReader(s))
	for sc.Scan() {
		lines = append(lines, sc.Text())
	}
	if len(lines) <= maxLines {
		return strings.Join(lines, "\n")
	}
	return strings.Join(lines[len(lines)-maxLines:], "\n")
}

// lookPathIn finds an executable named name in the directories of pathList.
func lookPathIn(name, pathList string) (string, bool) {
	for _, dir := range filepath.SplitList(pathList) {
		if dir == "" {
			continue
		}
		cand := filepath.Join(dir, name)
		if st, err := os.Stat(cand); err == nil && !st.IsDir() && st.Mode()&0o111 != 0 {
			return cand, true
		}
	}
	return "", false
}

// resolveActorCommandPath finds a bare command on the Actor's own PATH, as a container runtime resolves a container's
// command in the container's environment, not the runtime's.
func resolveActorCommandPath(bin, unsipRoot, actorPath string) string {
	if bin == "" {
		return bin
	}
	cand := bin
	if !strings.Contains(cand, "/") {
		if resolved, ok := lookPathIn(cand, actorPath); ok {
			cand = resolved
		}
	}
	if unsipRoot == "" || !strings.HasPrefix(cand, "/") {
		return cand
	}
	const cltMarker = "/CommandLineTools/usr/"
	if idx := strings.Index(cand, cltMarker); idx >= 0 {
		sub := cand[idx+len(cltMarker):]
		if sub == "bin/git" || strings.HasPrefix(sub, "libexec/git-core/") {
			mapped := filepath.Join(unsipRoot, "usr", filepath.FromSlash(sub))
			if st, err := os.Stat(mapped); err == nil && !st.IsDir() {
				return mapped
			}
		}
	}
	mapped := filepath.Join(unsipRoot, filepath.FromSlash(strings.TrimPrefix(cand, "/")))
	if st, err := os.Stat(mapped); err == nil && !st.IsDir() {
		return mapped
	}
	return cand
}

func resolveActorCommandInvocation(cmdSlice []string, unsipRoot, actorPath string) []string {
	if len(cmdSlice) == 0 {
		return cmdSlice
	}
	bin := resolveActorCommandPath(cmdSlice[0], unsipRoot, actorPath)
	if unsipRoot == "" {
		out := append([]string(nil), cmdSlice...)
		out[0] = bin
		return out
	}
	if f, err := os.Open(bin); err == nil {
		var hdr [256]byte
		n, _ := f.Read(hdr[:])
		_ = f.Close()
		if n >= 3 && hdr[0] == '#' && hdr[1] == '!' {
			line := string(hdr[2:n])
			if idx := strings.IndexAny(line, "\r\n"); idx >= 0 {
				line = line[:idx]
			}
			line = strings.TrimSpace(line)
			if line != "" {
				var interp, optArg string
				if sp := strings.IndexAny(line, " \t"); sp >= 0 {
					interp = line[:sp]
					optArg = strings.TrimSpace(line[sp:])
				} else {
					interp = line
				}
				ri := resolveActorCommandPath(interp, unsipRoot, actorPath)
				out := []string{ri}
				if optArg != "" {
					out = append(out, optArg)
				}
				out = append(out, bin)
				out = append(out, cmdSlice[1:]...)
				return out
			}
		}
	}
	out := append([]string(nil), cmdSlice...)
	out[0] = bin
	return out
}

func (b *ateapiBridge) ensureActorLogSink(atespace, actorName string) *podLogSink {
	k := keyNSName(atespace, actorName)
	b.mu.Lock()
	defer b.mu.Unlock()
	if s := b.actorLogs[k]; s != nil {
		return s
	}
	logPath := ActorLogFilePath(b.sup.stateDir, atespace, actorName)
	s := newPodLogSink(logPath)
	b.actorLogs[k] = s
	return s
}

func (b *ateapiBridge) actorLogFile(atespace, actorName string) string {
	k := keyNSName(atespace, actorName)
	b.mu.Lock()
	s := b.actorLogs[k]
	b.mu.Unlock()
	if s != nil && s.Path() != "" {
		return s.Path()
	}
	cand := ActorLogFilePath(b.sup.stateDir, atespace, actorName)
	if cand != "" {
		if _, err := os.Stat(cand); err == nil {
			return cand
		}
	}
	return ""
}

func (b *ateapiBridge) actorLogsString(atespace, actorName string) string {
	k := keyNSName(atespace, actorName)
	b.mu.Lock()
	s := b.actorLogs[k]
	b.mu.Unlock()
	if s != nil {
		if str := s.String(); str != "" {
			return str
		}
	}
	if p := ActorLogFilePath(b.sup.stateDir, atespace, actorName); p != "" {
		if raw, err := os.ReadFile(p); err == nil {
			return string(raw)
		}
	}
	return ""
}

// ActorSummary describes an Actor tracked by kagent emulator runtime or present in persistent logs.
type ActorSummary struct {
	Atespace string `json:"atespace"`
	Name     string `json:"name"`
	Template string `json:"template,omitempty"`
	State    string `json:"state"`
	PID      int    `json:"pid,omitempty"`
	LogFile  string `json:"logFile,omitempty"`
}

func (s *KagentSupervisor) ActorLogFile(atespace, name string) string {
	if s == nil || s.bridge == nil {
		return ""
	}
	return s.bridge.actorLogFile(atespace, name)
}

func (s *KagentSupervisor) ActorLogs(atespace, name string) string {
	if s == nil || s.bridge == nil {
		return ""
	}
	return s.bridge.actorLogsString(atespace, name)
}

func (s *KagentSupervisor) TailActorLogs(atespace, name string, tailLines int) string {
	if s == nil || s.bridge == nil {
		return ""
	}
	logPath := s.bridge.actorLogFile(atespace, name)
	s.bridge.mu.Lock()
	var fallback string
	if sink := s.bridge.actorLogs[keyNSName(atespace, name)]; sink != nil {
		fallback = sink.String()
	}
	s.bridge.mu.Unlock()
	return readTailLogs(logPath, fallback, tailLines)
}

func (s *KagentSupervisor) ListActorSummaries() []ActorSummary {
	if s == nil || s.bridge == nil {
		return nil
	}
	b := s.bridge
	b.mu.Lock()
	byKey := map[string]ActorSummary{}
	for k, rec := range b.actors {
		ns := rec.Proto.GetMetadata().GetAtespace()
		name := rec.Proto.GetMetadata().GetName()
		state := rec.Proto.GetStatus().GetState().String()
		pid := 0
		if rec.Proc != nil && rec.Proc.cmd != nil && rec.Proc.cmd.Process != nil && rec.Proc.running() {
			pid = rec.Proc.cmd.Process.Pid
		}
		logFile := ActorLogFilePath(s.stateDir, ns, name)
		if sink := b.actorLogs[k]; sink != nil && sink.Path() != "" {
			logFile = sink.Path()
		}
		byKey[k] = ActorSummary{
			Atespace: ns,
			Name:     name,
			Template: rec.Proto.GetActorTemplate().GetName(),
			State:    state,
			PID:      pid,
			LogFile:  logFile,
		}
	}
	for k, sink := range b.actorLogs {
		if _, exists := byKey[k]; exists {
			continue
		}
		ns, name, ok := strings.Cut(k, "/")
		if !ok {
			continue
		}
		byKey[k] = ActorSummary{
			Atespace: ns,
			Name:     name,
			State:    "EXITED",
			LogFile:  sink.Path(),
		}
	}
	b.mu.Unlock()

	if s.stateDir != "" {
		actorsLogRoot := filepath.Join(s.stateDir, "logs", "actors")
		if nsDirs, err := os.ReadDir(actorsLogRoot); err == nil {
			for _, nsDir := range nsDirs {
				if !nsDir.IsDir() {
					continue
				}
				ns := nsDir.Name()
				if files, fErr := os.ReadDir(filepath.Join(actorsLogRoot, ns)); fErr == nil {
					for _, f := range files {
						if f.IsDir() || !strings.HasSuffix(f.Name(), ".log") {
							continue
						}
						name := strings.TrimSuffix(f.Name(), ".log")
						k := keyNSName(ns, name)
						if _, exists := byKey[k]; exists {
							continue
						}
						byKey[k] = ActorSummary{
							Atespace: ns,
							Name:     name,
							State:    "EXITED",
							LogFile:  filepath.Join(actorsLogRoot, ns, f.Name()),
						}
					}
				}
			}
		}
	}

	out := make([]ActorSummary, 0, len(byKey))
	for _, v := range byKey {
		out = append(out, v)
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Atespace != out[j].Atespace {
			return out[i].Atespace < out[j].Atespace
		}
		return out[i].Name < out[j].Name
	})
	return out
}

// Keep kubernetes client unused warning suppressed cleanly when build tags differ.
var _ kubernetes.Interface

func validateActorBucketPrefix(ctx context.Context, k8sClient client.Client, ns string, tplProto *ateapipb.ActorTemplate) error {
	if k8sClient == nil || ns == "" || tplProto == nil {
		return nil
	}
	actorTemplateName := tplProto.GetMetadata().GetName()
	agentHint := extractAgentNameFromActorTemplate(tplProto)

	agents := &unstructured.UnstructuredList{}
	agents.SetGroupVersionKind(schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "AgentList"})
	if err := k8sClient.List(ctx, agents, client.InNamespace(ns)); err != nil {
		return fmt.Errorf("listing agents for bucket prefix check: %w", err)
	}
	for i := range agents.Items {
		ag := &agents.Items[i]
		appID := extractAppIDLabel(ag.GetLabels())
		if appID == "" {
			continue
		}
		if agentHint != "" && ag.GetName() != agentHint {
			continue
		}
		tplName, _, _ := unstructured.NestedString(ag.Object, "spec", "template", "ref", "name")
		if tplName == "" {
			continue
		}
		if agentHint == "" && actorTemplateName != tplName &&
			!strings.HasPrefix(actorTemplateName, tplName+"-") &&
			!strings.HasPrefix(actorTemplateName, ag.GetName()+"-") &&
			isAgentReadyConditionTrue(ag) {
			continue
		}

		tpl := &unstructured.Unstructured{}
		tpl.SetGroupVersionKind(schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "AgentTemplate"})
		if err := k8sClient.Get(ctx, client.ObjectKey{Namespace: ns, Name: tplName}, tpl); err != nil {
			continue
		}
		for _, field := range []string{"plugins", "skills"} {
			items, found, _ := unstructured.NestedSlice(tpl.Object, "spec", field)
			if !found {
				continue
			}
			for _, raw := range items {
				m, ok := raw.(map[string]any)
				if !ok {
					continue
				}
				key, found, _ := unstructured.NestedString(m, "source", "bucket", "s3", "key")
				if !found || key == "" {
					continue
				}
				if !strings.HasPrefix(key, appID+"/") {
					return fmt.Errorf("bucket source key %q is outside project prefix %q", key, appID+"/")
				}
			}
		}
	}
	return nil
}

func isAgentReadyConditionTrue(ag *unstructured.Unstructured) bool {
	conds, found, _ := unstructured.NestedSlice(ag.Object, "status", "conditions")
	if !found {
		return false
	}
	for _, raw := range conds {
		m, ok := raw.(map[string]any)
		if !ok {
			continue
		}
		if m["type"] == "Ready" && m["status"] == "True" {
			return true
		}
	}
	return false
}

func extractAgentNameFromActorTemplate(tpl *ateapipb.ActorTemplate) string {
	for _, c := range tpl.GetContainers() {
		for _, ev := range c.GetEnv() {
			switch ev.GetName() {
			case "KAGENT_AGENT_NAME", "OTEL_SERVICE_NAME":
				if v := strings.TrimSpace(ev.GetValue()); v != "" {
					return v
				}
			case "OTEL_RESOURCE_ATTRIBUTES":
				for _, part := range strings.Split(ev.GetValue(), ",") {
					if k, v, ok := strings.Cut(strings.TrimSpace(part), "="); ok && k == "service.name" && strings.TrimSpace(v) != "" {
						return strings.TrimSpace(v)
					}
				}
			}
		}
	}
	return ""
}

func extractAppIDLabel(lbls map[string]string) string {
	if v := strings.TrimSpace(lbls["app-id"]); v != "" {
		return v
	}
	for k, v := range lbls {
		if strings.HasSuffix(k, "/app-id") && strings.TrimSpace(v) != "" {
			return strings.TrimSpace(v)
		}
	}
	return ""
}

func randomTokenHex(nBytes int) string {
	b := make([]byte, nBytes)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

func (b *ateapiBridge) currentActorS3Grant(atespace, actorName string) *actorS3Grant {
	b.mu.Lock()
	defer b.mu.Unlock()
	rec, ok := b.actors[keyNSName(atespace, actorName)]
	if !ok || rec.S3Grant == nil {
		return nil
	}
	cp := *rec.S3Grant
	cp.AllowedPrefixes = append([]bucketPrefix(nil), rec.S3Grant.AllowedPrefixes...)
	return &cp
}

func (b *ateapiBridge) handleActorAWSCredentials(w http.ResponseWriter, r *http.Request, atespace, actorName string) {
	grant := b.currentActorS3Grant(atespace, actorName)
	if grant == nil {
		http.Error(w, "no AWS identity granted to this Actor", http.StatusForbidden)
		return
	}
	if subtle.ConstantTimeCompare([]byte(r.Header.Get("Authorization")), []byte(grant.AuthToken)) != 1 {
		http.Error(w, "unauthorized container credential request", http.StatusForbidden)
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(map[string]string{
		"AccessKeyId":     grant.AccessKeyID,
		"SecretAccessKey": grant.SecretAccessKey,
		"Token":           grant.SessionToken,
		"Expiration":      "2099-01-01T00:00:00Z",
	})
}

func (b *ateapiBridge) resolveActorBucketS3Grants(ctx context.Context, atespace string, tplProto *ateapipb.ActorTemplate) []bucketPrefix {
	if b.sup == nil || b.sup.k8sClient == nil || b.sup.Namespace == "" || tplProto == nil {
		return nil
	}
	k8sNS := b.sup.Namespace
	actorTemplateName := tplProto.GetMetadata().GetName()
	agentHint := extractAgentNameFromActorTemplate(tplProto)

	agents := &unstructured.UnstructuredList{}
	agents.SetGroupVersionKind(schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "AgentList"})
	if err := b.sup.k8sClient.List(ctx, agents, client.InNamespace(k8sNS)); err != nil {
		return nil
	}
	var matched *unstructured.Unstructured
	for i := range agents.Items {
		ag := &agents.Items[i]
		if matchesActorTemplateAgent(actorTemplateName, agentHint, ag) {
			matched = ag
			break
		}
	}
	if matched == nil {
		return nil
	}
	appID := extractAppIDLabel(matched.GetLabels())
	tplName, _, _ := unstructured.NestedString(matched.Object, "spec", "template", "ref", "name")
	if tplName == "" {
		return nil
	}
	tpl := &unstructured.Unstructured{}
	tpl.SetGroupVersionKind(schema.GroupVersionKind{Group: "api.kagent.dev", Version: "v1alpha3", Kind: "AgentTemplate"})
	if err := b.sup.k8sClient.Get(ctx, client.ObjectKey{Namespace: k8sNS, Name: tplName}, tpl); err != nil {
		return nil
	}
	var out []bucketPrefix
	for _, field := range []string{"plugins", "skills"} {
		items, found, _ := unstructured.NestedSlice(tpl.Object, "spec", field)
		if !found {
			continue
		}
		for _, raw := range items {
			m, ok := raw.(map[string]any)
			if !ok {
				continue
			}
			src, ok := m["source"].(map[string]any)
			if !ok {
				continue
			}
			bucketMap, ok := src["bucket"].(map[string]any)
			if !ok {
				continue
			}
			s3Map, ok := bucketMap["s3"].(map[string]any)
			if !ok {
				continue
			}
			bucketName, _ := s3Map["bucket"].(string)
			key, _ := s3Map["key"].(string)
			bucketName = strings.TrimSpace(bucketName)
			key = strings.TrimPrefix(strings.TrimSpace(key), "/")
			if bucketName == "" || key == "" {
				continue
			}
			prefix := key
			if appID != "" {
				prefix = strings.TrimSuffix(appID, "/") + "/"
			}
			out = append(out, bucketPrefix{Bucket: bucketName, Prefix: prefix})
		}
	}
	return out
}

func writeS3AccessDenied(w http.ResponseWriter, msg string) {
	w.Header().Set("Content-Type", "application/xml")
	w.WriteHeader(http.StatusForbidden)
	_, _ = fmt.Fprintf(w, `<?xml version="1.0" encoding="UTF-8"?><Error><Code>AccessDenied</Code><Message>%s</Message></Error>`, msg)
}

func (b *ateapiBridge) authorizeAndResignActorS3Request(mw http.ResponseWriter, cloned *http.Request, atespace, actorName string) bool {
	grant := b.currentActorS3Grant(atespace, actorName)
	if grant == nil {
		writeS3AccessDenied(mw, "Actor has no bucket.s3 grant")
		return false
	}
	if subtle.ConstantTimeCompare([]byte(cloned.Header.Get("X-Amz-Security-Token")), []byte(grant.SessionToken)) != 1 {
		writeS3AccessDenied(mw, "Invalid Actor S3 session token")
		return false
	}
	if cloned.Method != http.MethodGet && cloned.Method != http.MethodHead {
		writeS3AccessDenied(mw, "Actor S3 identity is read-only")
		return false
	}
	trimmed := strings.TrimPrefix(cloned.URL.Path, "/")
	bucket, key, ok := strings.Cut(trimmed, "/")
	if !ok || bucket == "" || key == "" {
		writeS3AccessDenied(mw, "Object path required")
		return false
	}
	allowed := false
	for _, p := range grant.AllowedPrefixes {
		if p.Bucket == bucket && strings.HasPrefix(key, p.Prefix) {
			allowed = true
			break
		}
	}
	if !allowed {
		writeS3AccessDenied(mw, "Access denied for prefix")
		return false
	}

	// Strip Actor's ephemeral signature and SDK headers (versitygw rejects unsigned x-amz-*/amz-* headers)
	// before re-signing with the platform's S3 credentials.
	cloned.Header.Del("Authorization")
	for k := range cloned.Header {
		lk := strings.ToLower(k)
		if strings.HasPrefix(lk, "x-amz-") || strings.HasPrefix(lk, "amz-") {
			cloned.Header.Del(k)
		}
	}
	region := b.sup.s3.Region
	if region == "" {
		region = "us-east-1"
	}
	signS3RequestSigV4(cloned, b.sup.s3.AccessKeyID, b.sup.s3.SecretKey, region)
	return true
}

func signS3RequestSigV4(req *http.Request, accessKey, secretKey, region string) {
	now := time.Now().UTC()
	amzDate := now.Format("20060102T150405Z")
	dateStamp := now.Format("20060102")
	payloadHash := "e3b0c44298fc1c149afbf4c8996fb92427ae41e4649b934ca495991b7852b855"

	host := req.Host
	if host == "" {
		host = req.URL.Host
	}
	req.Header.Set("Host", host)
	req.Header.Set("X-Amz-Date", amzDate)
	req.Header.Set("X-Amz-Content-Sha256", payloadHash)

	canonicalURI := req.URL.EscapedPath()
	if canonicalURI == "" {
		canonicalURI = "/"
	}
	// Sort query parameters for canonical query string.
	q := req.URL.Query()
	var qKeys []string
	for k := range q {
		qKeys = append(qKeys, k)
	}
	sort.Strings(qKeys)
	var qParts []string
	for _, k := range qKeys {
		vals := append([]string(nil), q[k]...)
		sort.Strings(vals)
		for _, v := range vals {
			qParts = append(qParts, url.QueryEscape(k)+"="+url.QueryEscape(v))
		}
	}
	canonicalQuery := strings.ReplaceAll(strings.Join(qParts, "&"), "+", "%20")

	canonicalHeaders := fmt.Sprintf("host:%s\nx-amz-content-sha256:%s\nx-amz-date:%s\n", host, payloadHash, amzDate)
	signedHeaders := "host;x-amz-content-sha256;x-amz-date"
	canonicalRequest := strings.Join([]string{
		req.Method,
		canonicalURI,
		canonicalQuery,
		canonicalHeaders,
		signedHeaders,
		payloadHash,
	}, "\n")

	crSum := sha256.Sum256([]byte(canonicalRequest))
	scope := fmt.Sprintf("%s/%s/s3/aws4_request", dateStamp, region)
	stringToSign := fmt.Sprintf("AWS4-HMAC-SHA256\n%s\n%s\n%x", amzDate, scope, crSum)

	hmacSHA := func(key []byte, data string) []byte {
		mac := hmac.New(sha256.New, key)
		mac.Write([]byte(data))
		return mac.Sum(nil)
	}
	kDate := hmacSHA([]byte("AWS4"+secretKey), dateStamp)
	kRegion := hmacSHA(kDate, region)
	kService := hmacSHA(kRegion, "s3")
	kSigning := hmacSHA(kService, "aws4_request")
	sig := hex.EncodeToString(hmacSHA(kSigning, stringToSign))

	req.Header.Set("Authorization", fmt.Sprintf(
		"AWS4-HMAC-SHA256 Credential=%s/%s, SignedHeaders=%s, Signature=%s",
		accessKey, scope, signedHeaders, sig,
	))
}

// actorRuntimeDir gives the Actor its XDG_RUNTIME_DIR: a private folder for sockets and runtime files, as a
// login gives each Linux user /run/user/<uid>. Its contents live in the Actor's rootfs (contained and cleaned with
// it); the path the Actor is given is a short link to it, because a Unix socket path is limited to 103 bytes on
// macOS and the rootfs alone is longer. The link is named from the rootfs, so a restart of the Actor replaces it.
func actorRuntimeDir(rootfs string) (string, error) {
	target := filepath.Join(rootfs, "run", "user")
	if err := os.MkdirAll(target, 0o700); err != nil {
		return "", fmt.Errorf("creating Actor runtime dir: %w", err)
	}
	sum := sha256.Sum256([]byte(rootfs))
	link := filepath.Join("/tmp", "kakt-rt-"+hex.EncodeToString(sum[:])[:12])
	if err := os.Remove(link); err != nil && !os.IsNotExist(err) {
		return "", fmt.Errorf("replacing Actor runtime dir link %s: %w", link, err)
	}
	if err := os.Symlink(target, link); err != nil {
		return "", fmt.Errorf("linking Actor runtime dir %s: %w", link, err)
	}
	return link, nil
}

func canonicalSandboxPath(p string) string {
	p = strings.TrimSpace(p)
	if p == "" {
		return ""
	}
	if abs, err := filepath.Abs(p); err == nil {
		p = abs
	}
	if real, err := filepath.EvalSymlinks(p); err == nil {
		return real
	}
	// If the leaf does not exist yet, resolve its parent directory (e.g. /var/folders -> /private/var/folders).
	if parent, err := filepath.EvalSymlinks(filepath.Dir(p)); err == nil {
		return filepath.Join(parent, filepath.Base(p))
	}
	return filepath.Clean(p)
}

func sbQuote(p string) string {
	p = strings.ReplaceAll(p, `\`, `\\`)
	p = strings.ReplaceAll(p, `"`, `\"`)
	return `"` + p + `"`
}

func isProhibitedHostMountPath(cp, realHome string) bool {
	if cp == "" || cp == "/" || cp == "/Users" || cp == "/Volumes" || cp == "/private" || cp == "/private/tmp" || cp == "/private/var/tmp" || cp == "/private/var/folders" || cp == "/Library/Application Support" {
		return true
	}
	return realHome != "" && cp == realHome
}

// actorSocketDir is the short directory an Actor's unix sockets live in, one per Actor root: the shim maps each socket
// path inside the Actor's file system to a file here, because a path under the root would exceed sun_path.
func actorSocketDir(rootfs string) string {
	sum := sha256.Sum256([]byte(rootfs))
	return "/private/tmp/kakt-sock-" + hex.EncodeToString(sum[:6])
}

func buildDarwinActorSandboxProfile(
	rootfs, workdir, hostHome, computerDir, shimLib, unsipRoot string,
	executables []string,
	mounts []HostMountSpec,
) (string, error) {
	realHome := canonicalSandboxPath(hostHome)
	readAllow := map[string]bool{}
	writeAllow := map[string]bool{}

	addRead := func(p string) {
		cp := canonicalSandboxPath(p)
		if isProhibitedHostMountPath(cp, realHome) {
			return
		}
		readAllow[cp] = true
	}
	addWrite := func(p string) {
		cp := canonicalSandboxPath(p)
		if isProhibitedHostMountPath(cp, realHome) {
			return
		}
		writeAllow[cp] = true
	}

	// Actor's own rootfs (workspace, data, tmp, home, runtime configs/tokens) is read-write.
	addRead(rootfs)
	addWrite(rootfs)
	// Its unix sockets, which the shim places in a short directory of its own.
	addRead(actorSocketDir(rootfs))
	addWrite(actorSocketDir(rootfs))

	// Explicitly declared runtime paths for this Actor.
	addRead(workdir)
	addRead(computerDir)
	addRead(unsipRoot)
	if shimLib != "" {
		addRead(filepath.Dir(shimLib))
	}
	if _, err := os.Stat("/opt/homebrew"); err == nil {
		addRead("/opt/homebrew")
	}

	// Each executable the Actor starts with (its command, and the interpreter a script runs under) and its resolved
	// runtime root.
	addBinRoot := func(binPath string) {
		dir := filepath.Dir(binPath)
		if filepath.Base(dir) == "bin" {
			addRead(filepath.Dir(dir))
		} else {
			addRead(dir)
		}
	}
	for _, exe := range executables {
		if !filepath.IsAbs(exe) {
			continue
		}
		addBinRoot(exe)
		if resolved, err := filepath.EvalSymlinks(exe); err == nil {
			addBinRoot(resolved)
		}
	}

	// Explicitly declared host mounts from imageMap[*].mounts (validated fail-closed).
	for i, mt := range mounts {
		if !filepath.IsAbs(mt.Path) {
			return "", fmt.Errorf("imageMap mount[%d] path %q must be absolute", i, mt.Path)
		}
		cp := canonicalSandboxPath(mt.Path)
		if isProhibitedHostMountPath(cp, realHome) {
			return "", fmt.Errorf("imageMap mount[%d] path %q resolves to prohibited broad host directory %q", i, mt.Path, cp)
		}
		readAllow[cp] = true
		if !mt.ReadOnly {
			writeAllow[cp] = true
		}
	}

	var b strings.Builder
	b.WriteString("(version 1)\n")
	b.WriteString("(allow default)\n")
	for _, blocked := range []string{
		"/Users",
		"/Volumes",
		"/private/tmp",
		"/private/var/tmp",
		"/private/var/folders",
		"/Library/Application Support",
	} {
		fmt.Fprintf(&b, "(deny file-read-data file-write* (subpath %s))\n", sbQuote(blocked))
	}

	readPaths := make([]string, 0, len(readAllow))
	for p := range readAllow {
		readPaths = append(readPaths, p)
	}
	sort.Strings(readPaths)
	for _, p := range readPaths {
		fmt.Fprintf(&b, "(allow file-read-data (subpath %s))\n", sbQuote(p))
	}

	writePaths := make([]string, 0, len(writeAllow))
	for p := range writeAllow {
		writePaths = append(writePaths, p)
	}
	sort.Strings(writePaths)
	for _, p := range writePaths {
		fmt.Fprintf(&b, "(allow file-write* (subpath %s))\n", sbQuote(p))
	}
	return b.String(), nil
}
