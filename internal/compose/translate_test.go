package compose

import (
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/compose-spec/compose-go/v2/types"
	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/mounts"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/run"
	"github.com/quasidock/quasidock/internal/store"
)

func TestTranslateEntrypointAndCommandMatrix(t *testing.T) {
	proj := &types.Project{Name: "proj", WorkingDir: t.TempDir()}
	imgWithEP := oci.AppConfig{ID: "node", Entrypoint: []string{"node.exe"}}
	imgNoEP := oci.AppConfig{ID: "tool"}
	ref := store.Ref{ID: "node", Manifest: "sha256:" + strings.Repeat("a", 64)}

	// 1. Default (neither entrypoint nor command set)
	t1, err := TranslateService(context.New(), proj, types.ServiceConfig{Name: "s1"}, ref, imgWithEP, QuasidockExtension{}, NetworkPlan{}, 1, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if t1.Options.Entrypoint != nil || len(t1.Options.Args) != 0 || t1.Options.LiteralEntrypoint {
		t.Fatalf("unexpected default entrypoint translation: %+v", t1.Options)
	}

	// 2. command only on image with entrypoint -> keep entrypoint via imgCfg.ID, LiteralEntrypoint=false
	t2, err := TranslateService(context.New(), proj, types.ServiceConfig{
		Name: "s2",
		ContainerSpec: types.ContainerSpec{
			Command: types.ShellCommand{"server.js", "--port", "8080"},
		},
	}, ref, imgWithEP, QuasidockExtension{}, NetworkPlan{}, 1, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if t2.Options.Entrypoint == nil || *t2.Options.Entrypoint != "node" || t2.Options.LiteralEntrypoint {
		t.Fatalf("expected keep-entrypoint node with LiteralEntrypoint=false, got ep=%v literal=%v", t2.Options.Entrypoint, t2.Options.LiteralEntrypoint)
	}
	if !slices.Equal(t2.Options.Args, []string{"server.js", "--port", "8080"}) {
		t.Fatalf("args = %v", t2.Options.Args)
	}

	// 3. Explicit entrypoint -> LiteralEntrypoint=true
	t3, err := TranslateService(context.New(), proj, types.ServiceConfig{
		Name: "s3",
		ContainerSpec: types.ContainerSpec{
			Entrypoint: types.ShellCommand{"cmd.exe", "/C"},
			Command:    types.ShellCommand{"echo hi"},
		},
	}, ref, imgWithEP, QuasidockExtension{}, NetworkPlan{}, 1, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if t3.Options.Entrypoint == nil || *t3.Options.Entrypoint != "cmd.exe" || !t3.Options.LiteralEntrypoint {
		t.Fatalf("expected literal cmd.exe, got ep=%v literal=%v", t3.Options.Entrypoint, t3.Options.LiteralEntrypoint)
	}
	if !slices.Equal(t3.Options.Args, []string{"/C", "echo hi"}) {
		t.Fatalf("args = %v", t3.Options.Args)
	}

	// 4. Empty entrypoint: [] -> clear entrypoint
	t4, err := TranslateService(context.New(), proj, types.ServiceConfig{
		Name: "s4",
		ContainerSpec: types.ContainerSpec{
			Entrypoint: types.ShellCommand{},
			Command:    types.ShellCommand{"worker.exe"},
		},
	}, ref, imgNoEP, QuasidockExtension{}, NetworkPlan{}, 1, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if t4.Options.Entrypoint == nil || *t4.Options.Entrypoint != "" || !t4.Options.LiteralEntrypoint {
		t.Fatalf("expected cleared empty entrypoint, got %+v", t4.Options.Entrypoint)
	}
}

func TestTranslateMountsAndNamedPipes(t *testing.T) {
	workDir := t.TempDir()
	proj := &types.Project{
		Name:       "proj",
		WorkingDir: workDir,
		Volumes: types.Volumes{
			"pgdata": {},
		},
	}
	ref := store.Ref{ID: "app", Manifest: "sha256:" + strings.Repeat("b", 64)}

	// Native image: ${data}/sub, named volume, anonymous volume, named pipe (classified as bind by compose-go).
	nativeCfg := oci.AppConfig{ID: "app"}
	svc := types.ServiceConfig{
		Name: "web",
		ContainerSpec: types.ContainerSpec{
			Volumes: []types.ServiceVolumeConfig{
				{Type: types.VolumeTypeBind, Source: "./src", Target: "${data}/src"},
				{Type: types.VolumeTypeVolume, Source: "pgdata", Target: "${data}/pg"},
				{Type: types.VolumeTypeVolume, Target: "${data}/anon"},
				{Type: types.VolumeTypeBind, Source: `\\.\pipe\docker_engine`, Target: `//./pipe/docker_engine`},
			},
		},
	}
	tr, err := TranslateService(context.New(), proj, svc, ref, nativeCfg, QuasidockExtension{}, NetworkPlan{}, 1, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tr.Options.Mounts) != 4 {
		t.Fatalf("got %d mounts: %+v", len(tr.Options.Mounts), tr.Options.Mounts)
	}
	if tr.Options.Mounts[0] != (mounts.Spec{Type: "bind", Source: filepath.Join(workDir, "src"), Target: "${data}/src"}) {
		t.Fatalf("unexpected bind mount: %+v", tr.Options.Mounts[0])
	}
	if tr.Options.Mounts[1] != (mounts.Spec{Type: "volume", Source: "proj_pgdata", Target: "${data}/pg"}) {
		t.Fatalf("unexpected named volume: %+v", tr.Options.Mounts[1])
	}
	if !tr.Options.Mounts[2].Anonymous || tr.Options.Mounts[2].Target != "${data}/anon" {
		t.Fatalf("unexpected anon volume: %+v", tr.Options.Mounts[2])
	}
	if tr.Options.Mounts[3] != (mounts.Spec{Type: "npipe", Source: `\\.\pipe\docker_engine`, Target: `\\.\pipe\docker_engine`}) {
		t.Fatalf("unexpected pipe mount: %+v", tr.Options.Mounts[3])
	}

	// MSYS2 rootfs image accepts /POSIX/PATH -> POSIXTarget.
	msysCfg := oci.AppConfig{ID: "php", Rootfs: oci.RootfsMSYS2}
	trMSYS, err := TranslateService(context.New(), proj, types.ServiceConfig{
		Name: "php",
		ContainerSpec: types.ContainerSpec{
			Volumes: []types.ServiceVolumeConfig{
				{Type: types.VolumeTypeVolume, Source: "pgdata", Target: "/var/lib/data"},
			},
		},
	}, ref, msysCfg, QuasidockExtension{}, NetworkPlan{}, 1, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if trMSYS.Options.Mounts[0].POSIXTarget != "/var/lib/data" {
		t.Fatalf("expected POSIXTarget /var/lib/data, got %+v", trMSYS.Options.Mounts[0])
	}

	// Reject :ro
	if _, err := TranslateService(context.New(), proj, types.ServiceConfig{
		Name: "ro",
		ContainerSpec: types.ContainerSpec{
			Volumes: []types.ServiceVolumeConfig{{Type: types.VolumeTypeBind, Source: "./src", Target: "${data}/src", ReadOnly: true}},
		},
	}, ref, nativeCfg, QuasidockExtension{}, NetworkPlan{}, 1, false, nil); err == nil {
		t.Fatal("expected error for read-only mount")
	}

	// Reject /path on native image with helpful $${data} hint
	_, err = TranslateService(context.New(), proj, types.ServiceConfig{
		Name: "badtarget",
		ContainerSpec: types.ContainerSpec{
			Volumes: []types.ServiceVolumeConfig{{Type: types.VolumeTypeBind, Source: "./src", Target: "/app/src"}},
		},
	}, ref, nativeCfg, QuasidockExtension{}, NetworkPlan{}, 1, false, nil)
	if err == nil || !strings.Contains(err.Error(), "$${data}") {
		t.Fatalf("expected $${data} hint error, got %v", err)
	}
}

func TestTranslatePortsResourcesUnsupportedAndConfigHash(t *testing.T) {
	proj := &types.Project{Name: "proj", WorkingDir: t.TempDir()}
	ref := store.Ref{ID: "app", Manifest: "sha256:" + strings.Repeat("c", 64)}
	imgCfg := oci.AppConfig{ID: "app"}

	grace := types.Duration(5 * time.Second)
	svc := types.ServiceConfig{
		Name:    "api",
		Restart: "on-failure:3",
		ContainerSpec: types.ContainerSpec{
			CPUS:            0.5,
			MemLimit:        types.UnitBytes(128 * 1024 * 1024),
			PidsLimit:       64,
			StopSignal:      "TERM",
			StopGracePeriod: &grace,
			NetworkMode:     "none",
			Hostname:        "api-host",
			Environment: types.MappingWithEquals{
				"FOO": strPtr("bar"),
				"BAZ": nil,
			},
		},
		WorkloadSpec: types.WorkloadSpec{
			Ports: []types.ServicePortConfig{
				{HostIP: "127.0.0.1", Published: "8080", Target: 80, Protocol: "tcp"},
			},
		},
	}

	tr, err := TranslateService(context.New(), proj, svc, ref, imgCfg, QuasidockExtension{}, NetworkPlan{}, 1, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if len(tr.Warnings) != 1 || !strings.Contains(tr.Warnings[0], "hostname") {
		t.Fatalf("expected hostname warning, got %v", tr.Warnings)
	}
	if tr.Options.Settings.Network == nil || *tr.Options.Settings.Network {
		t.Fatal("expected network_mode: none to set Settings.Network=false")
	}
	if tr.Options.StopSignal != run.SignalTERM || tr.Options.StopTimeout == nil || *tr.Options.StopTimeout != 5 {
		t.Fatalf("unexpected stop settings: sig=%q timeout=%v", tr.Options.StopSignal, tr.Options.StopTimeout)
	}
	if tr.Options.RestartPolicy != (store.RestartPolicy{Name: "on-failure", MaximumRetryCount: 3}) {
		t.Fatalf("unexpected restart policy: %+v", tr.Options.RestartPolicy)
	}
	if tr.Options.Resources.NanoCPUs != 500_000_000 || tr.Options.Resources.Memory != 128*1024*1024 || tr.Options.Resources.PidsLimit != 64 {
		t.Fatalf("unexpected resources: %+v", tr.Options.Resources)
	}

	// ConfigHash determinism and drift sensitivity.
	trAgain, err := TranslateService(context.New(), proj, svc, ref, imgCfg, QuasidockExtension{}, NetworkPlan{}, 1, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if tr.ConfigHash != trAgain.ConfigHash {
		t.Fatalf("ConfigHash not deterministic: %s vs %s", tr.ConfigHash, trAgain.ConfigHash)
	}
	ref2 := store.Ref{ID: "app", Manifest: "sha256:" + strings.Repeat("d", 64)}
	trDrift, err := TranslateService(context.New(), proj, svc, ref2, imgCfg, QuasidockExtension{}, NetworkPlan{}, 1, false, nil)
	if err != nil {
		t.Fatal(err)
	}
	if tr.ConfigHash == trDrift.ConfigHash {
		t.Fatal("expected ConfigHash to change when image manifest digest changes")
	}

	// Fail-fast checks.
	if _, err := TranslateService(context.New(), proj, types.ServiceConfig{
		Name:          "p",
		ContainerSpec: types.ContainerSpec{Privileged: true},
	}, ref, imgCfg, QuasidockExtension{}, NetworkPlan{}, 1, false, nil); err == nil {
		t.Fatal("expected privileged error")
	}
	if _, err := TranslateService(context.New(), proj, types.ServiceConfig{
		Name: "udp",
		WorkloadSpec: types.WorkloadSpec{
			Ports: []types.ServicePortConfig{{Published: "53", Target: 53, Protocol: "udp"}},
		},
	}, ref, imgCfg, QuasidockExtension{}, NetworkPlan{}, 1, false, nil); err == nil {
		t.Fatal("expected UDP error")
	}
}

func strPtr(s string) *string { return &s }
