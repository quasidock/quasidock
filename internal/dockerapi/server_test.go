package dockerapi_test

import (
	"archive/tar"
	"bytes"
	stdcontext "context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/quasidock/quasidock/internal/context"
	"github.com/quasidock/quasidock/internal/dockerapi"
	"github.com/quasidock/quasidock/internal/mirrors"
	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/store"
	"github.com/quasidock/quasidock/internal/testregistry"
	"github.com/quasidock/quasidock/internal/win32"
)

type testEnv struct {
	t      *testing.T
	store  *store.Store
	reg    *testregistry.Registry
	pipe   string
	client *http.Client
	cancel stdcontext.CancelFunc
	done   chan error
}

func startTestServer(t *testing.T, netBackend *dockerapi.NetworkBackend) *testEnv {
	return startTestServerWithEnv(t, netBackend, nil)
}

func startTestServerWithEnv(t *testing.T, netBackend *dockerapi.NetworkBackend, extraEnv map[string]string) *testEnv {
	t.Helper()
	st, err := store.Open(t.TempDir(), false, "")
	if err != nil {
		t.Fatal(err)
	}
	reg := testregistry.New()
	t.Cleanup(reg.Close)

	ctx := context.New()
	ctx.Store = st
	ctx.Env["QUASIDOCK_REGISTRY"] = reg.Host() + "/quasidock"
	for k, v := range extraEnv {
		ctx.Env[k] = v
	}
	ctx.Stdout = io.Discard
	ctx.Stderr = io.Discard

	pipeName := fmt.Sprintf(`\\.\pipe\quasidock-dockerapi-test-%d-%d`, os.Getpid(), time.Now().UnixNano())
	ln, err := win32.ListenPipeWithConfig(pipeName, win32.PipeConfig{
		AllowLowIntegrity: true,
		MessageMode:       true,
	})
	if err != nil {
		t.Fatal(err)
	}

	srvCtx, cancel := stdcontext.WithCancel(stdcontext.Background())
	srv := dockerapi.NewServer(ctx, netBackend)
	done := make(chan error, 1)
	go func() {
		done <- srv.Serve(srvCtx, ln.NetListener())
	}()

	transport := &http.Transport{
		DialContext: func(_ stdcontext.Context, _, _ string) (net.Conn, error) {
			return win32.DialPipeMessage(pipeName, time.Now().Add(5*time.Second))
		},
	}
	t.Cleanup(func() {
		transport.CloseIdleConnections()
		cancel()
		_ = ln.Close()
		if err := <-done; err != nil {
			t.Errorf("Serve: %v", err)
		}
		entries, _ := os.ReadDir(st.Path("deploy"))
		for _, entry := range entries {
			if entry.IsDir() {
				_, _ = st.DeleteDeployment("sha256:" + entry.Name())
			}
		}
	})

	return &testEnv{
		t:      t,
		store:  st,
		reg:    reg,
		pipe:   pipeName,
		client: &http.Client{Transport: transport, Timeout: 15 * time.Second},
		cancel: cancel,
		done:   done,
	}
}

type apiResponse struct {
	StatusCode int
	Header     http.Header
}

func (e *testEnv) doJSON(method, path string, body any) (apiResponse, []byte) {
	e.t.Helper()
	var r io.Reader
	if body != nil {
		b, err := json.Marshal(body)
		if err != nil {
			e.t.Fatal(err)
		}
		r = bytes.NewReader(b)
	}
	req, err := http.NewRequest(method, "http://docker"+path, r)
	if err != nil {
		e.t.Fatal(err)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := e.client.Do(req)
	if err != nil {
		e.t.Fatalf("%s %s: %v", method, path, err)
	}
	data, err := io.ReadAll(resp.Body)
	_ = resp.Body.Close()
	if err != nil {
		e.t.Fatalf("read %s %s: %v", method, path, err)
	}
	return apiResponse{StatusCode: resp.StatusCode, Header: resp.Header}, data
}

func publishDummyImage(t *testing.T, reg *testregistry.Registry, repo, tag, appID, ver string, customize ...func(*oci.AppConfig)) string {
	t.Helper()
	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	content := []byte("echo ok\r\n")
	if err := tw.WriteHeader(&tar.Header{Name: "app.cmd", Mode: 0o755, Size: int64(len(content)), Typeflag: tar.TypeReg}); err != nil {
		t.Fatal(err)
	}
	if _, err := tw.Write(content); err != nil {
		t.Fatal(err)
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	layer := oci.Descriptor{
		MediaType: oci.MediaTypeLayerTar,
		Digest:    reg.PutBlob(archive.Bytes()),
		Size:      int64(archive.Len()),
	}
	cfg := oci.AppConfig{
		ID:         appID,
		Version:    ver,
		Entrypoint: []string{"app.cmd"},
		Path:       []string{"."},
		Env:        map[string]string{"APP_ENV": "1"},
		Labels:     map[string]string{"app.role": "test"},
		Permissions: oci.Permissions{
			Sandbox: oci.SandboxLow,
			Services: []oci.Service{
				{Name: "http", Port: 8080},
			},
		},
	}
	for _, fn := range customize {
		fn(&cfg)
	}
	cfgBytes, err := oci.ToJSON(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfgDesc := oci.Descriptor{
		MediaType: oci.MediaTypeConfigV4,
		Digest:    reg.PutBlob(cfgBytes),
		Size:      int64(len(cfgBytes)),
	}
	manifest := oci.Manifest{
		SchemaVersion: 2,
		MediaType:     oci.MediaTypeManifest,
		Config:        cfgDesc,
		Layers:        []oci.Descriptor{layer},
		Annotations: map[string]string{
			"org.opencontainers.image.created": time.Now().UTC().Format(time.RFC3339),
		},
	}
	manifestBytes, err := oci.ToJSON(manifest)
	if err != nil {
		t.Fatal(err)
	}
	reg.PutManifest(repo, tag, manifestBytes)
	return reg.Host() + "/" + repo + ":" + tag
}

func TestSystemPingVersionInfoAndDF(t *testing.T) {
	env := startTestServer(t, nil)

	// Unversioned & versioned ping (GET + HEAD).
	for _, p := range []string{"/_ping", "/v1.24/_ping", "/v1.47/_ping"} {
		resp, data := env.doJSON(http.MethodGet, p, nil)
		if resp.StatusCode != http.StatusOK || string(data) != "OK" {
			t.Fatalf("GET %s = %d %q", p, resp.StatusCode, data)
		}
		if got := resp.Header.Get("Api-Version"); got != dockerapi.APIVersion {
			t.Fatalf("Api-Version = %q, want %q", got, dockerapi.APIVersion)
		}
		if got := resp.Header.Get("Ostype"); got != "windows" {
			t.Fatalf("Ostype = %q, want windows", got)
		}
	}
	headResp, headBody := env.doJSON(http.MethodHead, "/_ping", nil)
	if headResp.StatusCode != http.StatusOK || len(headBody) != 0 {
		t.Fatalf("HEAD /_ping = %d %q", headResp.StatusCode, headBody)
	}

	// Version
	resp, data := env.doJSON(http.MethodGet, "/v1.47/version", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/version = %d %s", resp.StatusCode, data)
	}
	var ver map[string]any
	if err := json.Unmarshal(data, &ver); err != nil {
		t.Fatal(err)
	}
	if ver["ApiVersion"] != dockerapi.APIVersion || ver["Os"] != "windows" {
		t.Fatalf("unexpected /version: %v", ver)
	}

	// Info
	resp, data = env.doJSON(http.MethodGet, "/v1.47/info", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/info = %d %s", resp.StatusCode, data)
	}
	var info map[string]any
	if err := json.Unmarshal(data, &info); err != nil {
		t.Fatal(err)
	}
	if info["Driver"] != "quasidock" || info["OSType"] != "windows" {
		t.Fatalf("unexpected /info: %v", info)
	}

	// System DF
	resp, data = env.doJSON(http.MethodGet, "/v1.47/system/df", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("/system/df = %d %s", resp.StatusCode, data)
	}
}

func TestImagesPullListInspectHistoryTagDeletePrune(t *testing.T) {
	env := startTestServer(t, nil)
	imgRef := publishDummyImage(t, env.reg, "demo/web", "1.0", "demo-web", "1.0")

	// Missing image returns 404 on container create.
	resp, data := env.doJSON(http.MethodPost, "/v1.47/containers/create?name=missing-img", map[string]any{
		"Image": imgRef,
	})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("create with missing image = %d %s, want 404", resp.StatusCode, data)
	}

	// Pull via POST /images/create.
	q := url.Values{}
	q.Set("fromImage", env.reg.Host()+"/demo/web")
	q.Set("tag", "1.0")
	resp, data = env.doJSON(http.MethodPost, "/v1.47/images/create?"+q.Encode(), nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), "Downloaded newer image") {
		t.Fatalf("pull = %d %s", resp.StatusCode, data)
	}

	// List images with filter.
	filters, _ := json.Marshal(map[string]map[string]bool{"label": {"app.role=test": true}})
	resp, data = env.doJSON(http.MethodGet, "/v1.47/images/json?filters="+url.QueryEscape(string(filters)), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("images/json = %d %s", resp.StatusCode, data)
	}
	var list []map[string]any
	if err := json.Unmarshal(data, &list); err != nil || len(list) != 1 {
		t.Fatalf("images list = %v %v", list, err)
	}

	// Inspect image with slashes and host:port in path.
	resp, data = env.doJSON(http.MethodGet, "/v1.47/images/"+imgRef+"/json", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("images inspect = %d %s", resp.StatusCode, data)
	}
	var inspected map[string]any
	if err := json.Unmarshal(data, &inspected); err != nil || inspected["Os"] != "windows" {
		t.Fatalf("inspected image = %v %v", inspected, err)
	}

	// Image history.
	resp, data = env.doJSON(http.MethodGet, "/v1.47/images/"+imgRef+"/history", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("images history = %d %s", resp.StatusCode, data)
	}
	var hist []map[string]any
	if err := json.Unmarshal(data, &hist); err != nil || len(hist) == 0 {
		t.Fatalf("history = %v %v", hist, err)
	}

	// Tag image.
	tagQ := url.Values{}
	tagQ.Set("repo", env.reg.Host()+"/demo/web")
	tagQ.Set("tag", "alias")
	resp, data = env.doJSON(http.MethodPost, "/v1.47/images/"+imgRef+"/tag?"+tagQ.Encode(), nil)
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("tag = %d %s", resp.StatusCode, data)
	}

	// Delete alias tag, then prune remaining unused image with dangling=false.
	resp, data = env.doJSON(http.MethodDelete, "/v1.47/images/"+env.reg.Host()+"/demo/web:alias", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete alias = %d %s", resp.StatusCode, data)
	}

	pruneFilters, _ := json.Marshal(map[string]map[string]bool{"dangling": {"false": true}})
	resp, data = env.doJSON(http.MethodPost, "/v1.47/images/prune?filters="+url.QueryEscape(string(pruneFilters)), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("images prune = %d %s", resp.StatusCode, data)
	}
	var pruned map[string]any
	if err := json.Unmarshal(data, &pruned); err != nil {
		t.Fatal(err)
	}
	if deleted, ok := pruned["ImagesDeleted"].([]any); !ok || len(deleted) == 0 {
		t.Fatalf("expected pruned images, got %v", pruned)
	}
}

func TestVolumesAndContainerCreateInspectMountsAndEvents(t *testing.T) {
	env := startTestServer(t, nil)
	imgRef := publishDummyImage(t, env.reg, "demo/app", "1", "demo-app", "1")
	q := url.Values{"fromImage": {env.reg.Host() + "/demo/app"}, "tag": {"1"}}
	resp, data := env.doJSON(http.MethodPost, "/v1.47/images/create?"+q.Encode(), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("pull = %d %s", resp.StatusCode, data)
	}

	// Create named volume and inspect/list it.
	resp, data = env.doJSON(http.MethodPost, "/v1.47/volumes/create", map[string]any{
		"Name":   "appdata",
		"Labels": map[string]string{"tier": "db"},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("volume create = %d %s", resp.StatusCode, data)
	}
	resp, data = env.doJSON(http.MethodGet, "/v1.47/volumes/appdata", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"tier":"db"`) {
		t.Fatalf("volume inspect = %d %s", resp.StatusCode, data)
	}

	// Create container with volume mount, npipe mount, ports, and Traefik labels.
	resp, data = env.doJSON(http.MethodPost, "/v1.47/containers/create?name=web1", map[string]any{
		"Image": imgRef,
		"Labels": map[string]string{
			"traefik.enable": "true",
			"com.test.key":   "val",
		},
		"HostConfig": map[string]any{
			"Binds": []string{
				"appdata:${data}/app",
				`//./pipe/docker_engine://./pipe/docker_engine`,
			},
			"PortBindings": map[string]any{
				"8080/tcp": []map[string]string{{"HostIp": "127.0.0.1", "HostPort": "0"}},
			},
		},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("container create = %d %s", resp.StatusCode, data)
	}
	var created struct {
		Id string `json:"Id"`
	}
	if err := json.Unmarshal(data, &created); err != nil || created.Id == "" {
		t.Fatalf("create response = %s %v", data, err)
	}
	filters := url.QueryEscape(`{"label":["traefik.enable=true","com.test.key=other"]}`)
	resp, data = env.doJSON(http.MethodGet, "/v1.47/containers/json?all=1&filters="+filters, nil)
	if resp.StatusCode != http.StatusOK || strings.Contains(string(data), created.Id) {
		t.Fatalf("mismatched label filter accepted the container: %d %s", resp.StatusCode, data)
	}
	resp, data = env.doJSON(http.MethodPost, "/v1.47/containers/create?name=volume-consumer", map[string]any{
		"Image": imgRef, "HostConfig": map[string]any{"VolumesFrom": []string{"web1:rw"}},
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("inherit volume = %d %s", resp.StatusCode, data)
	}
	resp, data = env.doJSON(http.MethodGet, "/v1.47/containers/volume-consumer/json", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"Name":"appdata"`) || strings.Contains(string(data), `"Type":"npipe"`) {
		t.Fatalf("inspect inherited mounts = %d %s", resp.StatusCode, data)
	}
	resp, data = env.doJSON(http.MethodDelete, "/v1.47/containers/volume-consumer", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("remove volume consumer = %d %s", resp.StatusCode, data)
	}

	// Volume cannot be deleted while referenced by container (409 Conflict).
	resp, data = env.doJSON(http.MethodDelete, "/v1.47/volumes/appdata", nil)
	if resp.StatusCode != http.StatusConflict {
		t.Fatalf("delete referenced volume = %d %s, want 409", resp.StatusCode, data)
	}

	// Inspect container: check synthetic bridge network, ExposedPorts, and npipe mount.
	resp, data = env.doJSON(http.MethodGet, "/v1.47/containers/"+created.Id+"/json", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("inspect = %d %s", resp.StatusCode, data)
	}
	var insp struct {
		Name   string `json:"Name"`
		Mounts []struct {
			Type        string `json:"Type"`
			Source      string `json:"Source"`
			Destination string `json:"Destination"`
		} `json:"Mounts"`
		Config struct {
			Labels       map[string]string   `json:"Labels"`
			ExposedPorts map[string]struct{} `json:"ExposedPorts"`
		} `json:"Config"`
		NetworkSettings struct {
			IPAddress string                    `json:"IPAddress"`
			Networks  map[string]map[string]any `json:"Networks"`
		} `json:"NetworkSettings"`
	}
	if err := json.Unmarshal(data, &insp); err != nil {
		t.Fatal(err)
	}
	if insp.Name != "/web1" || insp.NetworkSettings.IPAddress != "127.0.0.1" {
		t.Fatalf("unexpected inspect name/ip: %+v", insp)
	}
	if _, ok := insp.NetworkSettings.Networks["bridge"]; !ok {
		t.Fatalf("expected synthetic bridge network, got %+v", insp.NetworkSettings.Networks)
	}
	if _, ok := insp.Config.ExposedPorts["8080/tcp"]; !ok {
		t.Fatalf("expected 8080/tcp in ExposedPorts, got %+v", insp.Config.ExposedPorts)
	}
	foundPipe := false
	for _, m := range insp.Mounts {
		if m.Type == "npipe" && m.Source == `\\.\pipe\docker_engine` && m.Destination == `\\.\pipe\docker_engine` {
			foundPipe = true
		}
	}
	if !foundPipe {
		t.Fatalf("expected npipe mount in inspect, got %+v", insp.Mounts)
	}

	// List containers with label filter.
	lblFilter, _ := json.Marshal(map[string][]string{"label": {"traefik.enable=true"}})
	resp, data = env.doJSON(http.MethodGet, "/v1.47/containers/json?all=1&filters="+url.QueryEscape(string(lblFilter)), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("containers/json = %d %s", resp.StatusCode, data)
	}
	var ctrs []map[string]any
	if err := json.Unmarshal(data, &ctrs); err != nil || len(ctrs) != 1 {
		t.Fatalf("filtered containers = %v %v", ctrs, err)
	}

	// Rename & update resources on created container.
	resp, data = env.doJSON(http.MethodPost, "/v1.47/containers/"+created.Id+"/rename?name=web2", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("rename = %d %s", resp.StatusCode, data)
	}
	resp, data = env.doJSON(http.MethodPost, "/v1.47/containers/"+created.Id+"/update", map[string]any{
		"Memory":        int64(64 << 20),
		"RestartPolicy": map[string]any{"Name": "on-failure", "MaximumRetryCount": 2},
	})
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("update = %d %s", resp.StatusCode, data)
	}

	// Events replay with label filter includes create/rename/update events.
	evFilter, _ := json.Marshal(map[string]map[string]bool{"label": {"traefik.enable=true": true}})
	until := time.Now().Add(200 * time.Millisecond).UTC().Format(time.RFC3339Nano)
	resp, data = env.doJSON(http.MethodGet, fmt.Sprintf("/v1.47/events?since=1&until=%s&filters=%s", url.QueryEscape(until), url.QueryEscape(string(evFilter))), nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("events = %d %s", resp.StatusCode, data)
	}
	if !strings.Contains(string(data), `"Action":"create"`) || !strings.Contains(string(data), `"traefik.enable":"true"`) {
		t.Fatalf("expected labeled create event, got: %s", data)
	}

	// Container prune removes created/stopped container, then volume delete succeeds.
	resp, data = env.doJSON(http.MethodPost, "/v1.47/containers/prune", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), created.Id) {
		t.Fatalf("containers/prune = %d %s", resp.StatusCode, data)
	}
	resp, data = env.doJSON(http.MethodDelete, "/v1.47/volumes/appdata", nil)
	if resp.StatusCode != http.StatusNoContent {
		t.Fatalf("delete unreferenced volume = %d %s", resp.StatusCode, data)
	}
}

func TestDockerAPIEventsLiveStream(t *testing.T) {
	env := startTestServer(t, nil)
	reqCtx, cancel := stdcontext.WithCancel(stdcontext.Background())
	defer cancel()

	// Use a dedicated streaming client without the 10s request timeout.
	streamClient := &http.Client{Transport: env.client.Transport}
	req, err := http.NewRequestWithContext(reqCtx, http.MethodGet, "http://quasidock/v1.47/events", nil)
	if err != nil {
		t.Fatal(err)
	}
	resp, err := streamClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /events = %d", resp.StatusCode)
	}

	type streamEvent struct {
		Type   string `json:"Type"`
		Action string `json:"Action"`
		Actor  struct {
			Attributes map[string]string `json:"Attributes"`
		} `json:"Actor"`
	}
	gotCh := make(chan streamEvent, 4)
	errCh := make(chan error, 1)
	go func() {
		dec := json.NewDecoder(resp.Body)
		for {
			var ev streamEvent
			if err := dec.Decode(&ev); err != nil {
				errCh <- err
				return
			}
			gotCh <- ev
		}
	}()

	if _, err := env.store.CreateContainer("live-stream-ctr", store.ContainerRecord{}); err != nil {
		t.Fatal(err)
	}

	// Safety fallback ticker is 5s, so receiving in < 2s proves EventWatcher woke the stream.
	select {
	case ev := <-gotCh:
		if ev.Type != "container" || ev.Action != "create" || ev.Actor.Attributes["name"] != "live-stream-ctr" {
			t.Fatalf("unexpected live event: %+v", ev)
		}
	case err := <-errCh:
		t.Fatalf("events stream error: %v", err)
	case <-time.After(2 * time.Second):
		t.Fatal("timed out waiting for live /events notification")
	}
}

func TestNetworksWithUnavailableAndMockHCN(t *testing.T) {
	// 1. Even when HCN is unavailable, GET /networks and /networks/bridge succeed.
	unavailable := &dockerapi.NetworkBackend{
		List: func() ([]win32.HCNNetwork, error) { return nil, win32.ErrHCNUnavailable },
	}
	env1 := startTestServer(t, unavailable)
	resp, data := env1.doJSON(http.MethodGet, "/v1.47/networks", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"Name":"bridge"`) {
		t.Fatalf("GET /networks with HCN unavailable = %d %s", resp.StatusCode, data)
	}
	resp, data = env1.doJSON(http.MethodGet, "/v1.47/networks/bridge", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"Id":"quasidock-default"`) {
		t.Fatalf("GET /networks/bridge = %d %s", resp.StatusCode, data)
	}

	// 2. Mock HCN backend supports create, list, inspect, delete, and prune.
	var mu sync.Mutex
	nets := map[string]win32.HCNNetwork{}
	mock := &dockerapi.NetworkBackend{
		List: func() ([]win32.HCNNetwork, error) {
			mu.Lock()
			defer mu.Unlock()
			out := make([]win32.HCNNetwork, 0, len(nets))
			for _, n := range nets {
				out = append(out, n)
			}
			return out, nil
		},
		CreatePrivate: func(name string, track func(string) error) (string, error) {
			mu.Lock()
			defer mu.Unlock()
			id := "11111111-2222-3333-4444-555555555555"
			if err := track(id); err != nil {
				return "", err
			}
			nets[id] = win32.HCNNetwork{ID: id, Name: name, Driver: "private"}
			return id, nil
		},
		Inspect: func(id string) (win32.HCNNetworkDetails, error) {
			mu.Lock()
			defer mu.Unlock()
			n, ok := nets[id]
			if !ok {
				return win32.HCNNetworkDetails{}, win32.ErrHCNNetworkNotFound
			}
			return win32.HCNNetworkDetails{HCNNetwork: n}, nil
		},
		LockMutation: func() (func(), error) { return func() {}, nil },
		HasEndpoints: func(string) (bool, error) { return false, nil },
		DeleteNetwork: func(id string) error {
			mu.Lock()
			defer mu.Unlock()
			if _, ok := nets[id]; !ok {
				return errors.New("not found")
			}
			delete(nets, id)
			return nil
		},
	}
	env2 := startTestServer(t, mock)
	resp, data = env2.doJSON(http.MethodPost, "/v1.47/networks/create", map[string]any{"Name": "appnet", "Driver": "private"})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("networks/create = %d %s", resp.StatusCode, data)
	}
	resp, data = env2.doJSON(http.MethodGet, "/v1.47/networks/appnet", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"Driver":"private"`) {
		t.Fatalf("networks/inspect = %d %s", resp.StatusCode, data)
	}
	resp, data = env2.doJSON(http.MethodPost, "/v1.47/networks/prune", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"appnet"`) {
		t.Fatalf("networks/prune = %d %s", resp.StatusCode, data)
	}
	resp, _ = env2.doJSON(http.MethodGet, "/v1.47/networks/appnet", nil)
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("expected 404 after prune, got %d", resp.StatusCode)
	}
}

func TestBridgeNetworksWithoutHCNPermission(t *testing.T) {
	env := startTestServer(t, &dockerapi.NetworkBackend{
		List:          func() ([]win32.HCNNetwork, error) { return nil, syscall.ERROR_ACCESS_DENIED },
		CreatePrivate: func(string, func(string) error) (string, error) { return "", syscall.ERROR_ACCESS_DENIED },
		LockMutation:  func() (func(), error) { return func() {}, nil },
		DeleteNetwork: func(string) error { return syscall.ERROR_ACCESS_DENIED },
	})
	request := func(method, path string, body any, status int) []byte {
		t.Helper()
		resp, data := env.doJSON(method, "/v1.47"+path, body)
		if resp.StatusCode != status {
			t.Fatalf("%s %s = %d %s, want %d", method, path, resp.StatusCode, data, status)
		}
		return data
	}
	create := map[string]any{
		"Name": "ddev_default", "Driver": "bridge",
		"Labels": map[string]string{"com.ddev.test": "true"},
	}
	var network struct{ Id string }
	data := request(http.MethodPost, "/networks/create", create, http.StatusCreated)
	if err := json.Unmarshal(data, &network); err != nil || len(network.Id) != 64 {
		t.Fatalf("invalid network create response: %s (%v)", data, err)
	}
	request(http.MethodPost, "/networks/create", create, http.StatusConflict)
	request(http.MethodPost, "/networks/create", map[string]any{"Name": "private-app", "Driver": "private"}, http.StatusForbidden)
	request(http.MethodPost, "/networks/create", map[string]string{"Name": "project_default"}, http.StatusCreated)

	labelQuery := url.QueryEscape(`{"label":{"com.ddev.test=true":true}}`)
	data = request(http.MethodGet, "/networks?filters="+labelQuery, nil, http.StatusOK)
	if !strings.Contains(string(data), network.Id) || strings.Contains(string(data), "project_default") {
		t.Fatalf("unexpected filtered network list: %s", data)
	}
	data = request(http.MethodGet, "/networks/"+network.Id[:12], nil, http.StatusOK)
	if !strings.Contains(string(data), `"Driver":"bridge"`) || !strings.Contains(string(data), `"com.ddev.test":"true"`) {
		t.Fatalf("unexpected bridge network inspect: %s", data)
	}
	image := publishDummyImage(t, env.reg, "quasidock/bridge-app", "1.0", "bridge-app", "1.0")
	request(http.MethodPost, "/images/create?fromImage="+url.QueryEscape(image), nil, http.StatusOK)
	request(http.MethodPost, "/containers/create?name=bridge-app", map[string]any{
		"Image":            image,
		"HostConfig":       map[string]string{"NetworkMode": "ddev_default"},
		"NetworkingConfig": map[string]any{"EndpointsConfig": map[string]any{"ddev_default": map[string]any{"Aliases": []string{"app.ddev.site"}}}},
	}, http.StatusCreated)
	member := map[string]string{"Container": "bridge-app"}
	request(http.MethodPost, "/networks/project_default/connect", member, http.StatusOK)
	data = request(http.MethodGet, "/containers/bridge-app/json", nil, http.StatusOK)
	if !strings.Contains(string(data), `"ddev_default":{"NetworkID":"`+network.Id+`"`) || !strings.Contains(string(data), `"project_default":{"NetworkID":`) || !strings.Contains(string(data), `"Aliases":["app.ddev.site"]`) {
		t.Fatalf("missing bridge memberships: %s", data)
	}
	request(http.MethodDelete, "/networks/ddev_default", nil, http.StatusConflict)
	data = request(http.MethodPost, "/networks/prune", nil, http.StatusOK)
	if !strings.Contains(string(data), `"NetworksDeleted":[]`) {
		t.Fatalf("pruned a referenced bridge network: %s", data)
	}
	request(http.MethodPost, "/networks/ddev_default/disconnect", member, http.StatusOK)
	request(http.MethodPost, "/networks/project_default/disconnect", member, http.StatusOK)
	request(http.MethodDelete, "/networks/project_default", nil, http.StatusNoContent)
	data = request(http.MethodPost, "/networks/prune?filters="+labelQuery, nil, http.StatusOK)
	if !strings.Contains(string(data), `"NetworksDeleted":["ddev_default"]`) {
		t.Fatalf("bridge network was not pruned: %s", data)
	}
	request(http.MethodGet, "/networks/ddev_default", nil, http.StatusNotFound)
}

func TestDockerAPIMSYS2UserConfig(t *testing.T) {
	env := startTestServer(t, nil)

	var archive bytes.Buffer
	tw := tar.NewWriter(&archive)
	for _, f := range []struct{ name, body string }{
		{"usr/bin/msys-2.0.dll", "dll"},
		{"usr/bin/bash.exe", "bash"},
	} {
		if err := tw.WriteHeader(&tar.Header{Name: f.name, Mode: 0o755, Size: int64(len(f.body)), Typeflag: tar.TypeReg}); err != nil {
			t.Fatal(err)
		}
		if _, err := tw.Write([]byte(f.body)); err != nil {
			t.Fatal(err)
		}
	}
	if err := tw.Close(); err != nil {
		t.Fatal(err)
	}
	layerDesc, err := env.store.PutBlob(archive.Bytes(), oci.MediaTypeLayerTar)
	if err != nil {
		t.Fatal(err)
	}
	cfg := oci.AppConfig{
		FormatVersion: 5,
		Rootfs:        oci.RootfsMSYS2,
		User:          "www-data",
		ID:            "msys-api-app",
		Version:       "1.0",
		Entrypoint:    []string{"/usr/bin/bash"},
		Path:          []string{"usr/bin"},
		Permissions:   oci.Permissions{Sandbox: oci.SandboxLow},
	}
	cfgBytes, err := oci.ToJSON(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfgDesc, err := env.store.PutBlob(cfgBytes, oci.MediaTypeConfigV5)
	if err != nil {
		t.Fatal(err)
	}
	manifest := oci.Manifest{
		SchemaVersion: 2,
		MediaType:     oci.MediaTypeManifest,
		Config:        cfgDesc,
		Layers:        []oci.Descriptor{layerDesc},
	}
	mBytes, err := oci.ToJSON(manifest)
	if err != nil {
		t.Fatal(err)
	}
	mDesc, err := env.store.PutBlob(mBytes, oci.MediaTypeManifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.store.RegisterImage(store.Ref{ID: cfg.ID, Version: cfg.Version, Manifest: mDesc.Digest}, env.reg.Host()+"/quasidock/msys-api-app:1.0", true); err != nil {
		t.Fatal(err)
	}

	// Image inspect exposes Config.User.
	resp, data := env.doJSON(http.MethodGet, "/v1.47/images/msys-api-app/json", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"User":"www-data"`) {
		t.Fatalf("GET /images/msys-api-app/json = %d %s", resp.StatusCode, data)
	}

	// Container create inherits image User when omitted.
	resp, data = env.doJSON(http.MethodPost, "/v1.47/containers/create?name=u-default", map[string]any{
		"Image": "msys-api-app",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create default user = %d %s", resp.StatusCode, data)
	}
	resp, data = env.doJSON(http.MethodGet, "/v1.47/containers/u-default/json", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"User":"www-data"`) {
		t.Fatalf("inspect default user = %d %s", resp.StatusCode, data)
	}

	// Container create accepts explicit POSIX User override.
	resp, data = env.doJSON(http.MethodPost, "/v1.47/containers/create?name=u-override", map[string]any{
		"Image": "msys-api-app",
		"User":  "1001:50",
	})
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("create override user = %d %s", resp.StatusCode, data)
	}
	resp, data = env.doJSON(http.MethodGet, "/v1.47/containers/u-override/json", nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), `"User":"1001:50"`) {
		t.Fatalf("inspect override user = %d %s", resp.StatusCode, data)
	}

	// Invalid POSIX user syntax is rejected on create.
	resp, _ = env.doJSON(http.MethodPost, "/v1.47/containers/create?name=u-bad", map[string]any{
		"Image": "msys-api-app",
		"User":  ":1000",
	})
	if resp.StatusCode == http.StatusCreated {
		t.Fatal("expected invalid POSIX user ':1000' to be rejected")
	}
}

func TestBuildPruneAndSystemDFBuildCache(t *testing.T) {
	env := startTestServer(t, nil)

	// Seed a build-only image + build cache marker + download file.
	layerDesc, err := env.store.PutBlob([]byte("cache-layer"), oci.MediaTypeLayerTar)
	if err != nil {
		t.Fatal(err)
	}
	cfg := oci.AppConfig{ID: "dfcache", Version: "1.0", Entrypoint: []string{"app.cmd"}, Path: []string{"."}}
	cfgBytes, err := oci.ToJSON(cfg)
	if err != nil {
		t.Fatal(err)
	}
	cfgDesc, err := env.store.PutBlob(cfgBytes, oci.MediaTypeConfigV4)
	if err != nil {
		t.Fatal(err)
	}
	m := oci.Manifest{SchemaVersion: 2, MediaType: oci.MediaTypeManifest, Config: cfgDesc, Layers: []oci.Descriptor{layerDesc}}
	mBytes, err := oci.ToJSON(m)
	if err != nil {
		t.Fatal(err)
	}
	mDesc, err := env.store.PutBlob(mBytes, oci.MediaTypeManifest)
	if err != nil {
		t.Fatal(err)
	}
	if err := env.store.MarkBuildImage(mDesc.Digest); err != nil {
		t.Fatal(err)
	}
	if err := env.store.WriteBuildCache("df-key", mDesc.Digest); err != nil {
		t.Fatal(err)
	}

	resp, data := env.doJSON(http.MethodGet, "/v1.47/system/df", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /system/df = %d %s", resp.StatusCode, data)
	}
	var df struct {
		BuildCache []map[string]any `json:"BuildCache"`
	}
	if err := json.Unmarshal(data, &df); err != nil {
		t.Fatal(err)
	}
	if len(df.BuildCache) == 0 {
		t.Fatalf("expected non-empty BuildCache in /system/df, got %s", data)
	}

	resp, data = env.doJSON(http.MethodPost, "/v1.47/build/prune", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("POST /build/prune = %d %s", resp.StatusCode, data)
	}
	var pruned struct {
		CachesDeleted  []string `json:"CachesDeleted"`
		SpaceReclaimed uint64   `json:"SpaceReclaimed"`
	}
	if err := json.Unmarshal(data, &pruned); err != nil {
		t.Fatal(err)
	}
	if len(pruned.CachesDeleted) == 0 || pruned.SpaceReclaimed == 0 {
		t.Fatalf("expected build cache entries deleted, got %s", data)
	}
	if env.store.HasBlob(mDesc.Digest) {
		t.Fatal("expected unreferenced build-only manifest blob to be reclaimed")
	}
}

func TestDockerAPIDockerHubRedirectAndMirrors(t *testing.T) {
	env := startTestServer(t, nil)
	publishDummyImage(t, env.reg, "quasidock/web", "1.0", "web", "1.0")
	publishDummyImage(t, env.reg, "quasidock/ddev/web", "1.0", "ddev-web", "1.0")

	// Missing image returns 404 before pull.
	resp, data := env.doJSON(http.MethodPost, "/v1.47/containers/create?name=missing-hub", map[string]any{
		"Image": "docker.io/library/web:1.0",
	})
	if resp.StatusCode != http.StatusNotFound {
		t.Fatalf("create missing = %d %s, want 404", resp.StatusCode, data)
	}

	// Pull docker.io/library/web:1.0 and ddev/web:1.0 through automatic redirection.
	for _, tc := range []struct {
		fromImage string
		tag       string
		ref       string
		ctrName   string
		filter    string
	}{
		{"docker.io/library/web", "1.0", "docker.io/library/web:1.0", "hub-lib", "web:1.0"},
		{"ddev/web", "1.0", "ddev/web:1.0", "hub-org", "ddev/web:1.0"},
	} {
		q := url.Values{"fromImage": {tc.fromImage}, "tag": {tc.tag}}
		resp, data = env.doJSON(http.MethodPost, "/v1.47/images/create?"+q.Encode(), nil)
		if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), "Redirecting to ") || !strings.Contains(string(data), "Downloaded newer image") {
			t.Fatalf("pull %s:%s = %d %s", tc.fromImage, tc.tag, resp.StatusCode, data)
		}

		resp, data = env.doJSON(http.MethodPost, "/v1.47/containers/create?name="+tc.ctrName, map[string]any{
			"Image": tc.ref,
		})
		if resp.StatusCode != http.StatusCreated {
			t.Fatalf("create %s = %d %s", tc.ref, resp.StatusCode, data)
		}
		var created struct{ Id string }
		if err := json.Unmarshal(data, &created); err != nil {
			t.Fatal(err)
		}
		resp, _ = env.doJSON(http.MethodDelete, "/v1.47/containers/"+created.Id, nil)
		if resp.StatusCode != http.StatusNoContent {
			t.Fatalf("delete container = %d", resp.StatusCode)
		}

		resp, data = env.doJSON(http.MethodGet, "/v1.47/images/"+tc.ref+"/json", nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("inspect %s = %d %s", tc.ref, resp.StatusCode, data)
		}

		filters, _ := json.Marshal(map[string]map[string]bool{"reference": {tc.filter: true}})
		resp, data = env.doJSON(http.MethodGet, "/v1.47/images/json?filters="+url.QueryEscape(string(filters)), nil)
		if resp.StatusCode != http.StatusOK {
			t.Fatalf("images/json = %d %s", resp.StatusCode, data)
		}
		var list []map[string]any
		if err := json.Unmarshal(data, &list); err != nil || len(list) != 1 {
			t.Fatalf("images list for %s = %v %v", tc.filter, list, err)
		}
	}

	resp, data = env.doJSON(http.MethodDelete, "/v1.47/images/ddev/web:1.0", nil)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("delete ddev/web:1.0 = %d %s", resp.StatusCode, data)
	}

	// Custom mirror rules via mirrors.json and QUASIDOCK_REGISTRY_MIRRORS.
	if _, _, err := mirrors.AddRule(env.store.Root, "axllent/mailpit", "web"); err != nil {
		t.Fatal(err)
	}
	q := url.Values{"fromImage": {"axllent/mailpit"}, "tag": {"1.0"}}
	resp, data = env.doJSON(http.MethodPost, "/v1.47/images/create?"+q.Encode(), nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), "Redirecting to "+env.reg.Host()+"/quasidock/web:1.0") || !strings.Contains(string(data), "Downloaded newer image") {
		t.Fatalf("custom mirrors.json pull = %d %s", resp.StatusCode, data)
	}

	envMirrors := startTestServerWithEnv(t, nil, map[string]string{
		mirrors.RegistryMirrorsVar: "ghcr.io/upstream/app=web",
	})
	publishDummyImage(t, envMirrors.reg, "quasidock/web", "1.0", "web", "1.0")
	q = url.Values{"fromImage": {"ghcr.io/upstream/app"}, "tag": {"1.0"}}
	resp, data = envMirrors.doJSON(http.MethodPost, "/v1.47/images/create?"+q.Encode(), nil)
	if resp.StatusCode != http.StatusOK || !strings.Contains(string(data), "Redirecting to "+envMirrors.reg.Host()+"/quasidock/web:1.0") || !strings.Contains(string(data), "Downloaded newer image") {
		t.Fatalf("env mirror pull = %d %s", resp.StatusCode, data)
	}

	// Disabling Docker Hub redirect prevents redirecting docker.io pulls to env.reg.
	envOff := startTestServerWithEnv(t, nil, map[string]string{
		mirrors.DockerHubRedirectVar: "false",
	})
	publishDummyImage(t, envOff.reg, "quasidock/web", "1.0", "web", "1.0")
	q = url.Values{"fromImage": {"docker.io/library/quasidock-nonexistent-repo"}, "tag": {"1.0"}}
	resp, data = envOff.doJSON(http.MethodPost, "/v1.47/images/create?"+q.Encode(), nil)
	if resp.StatusCode != http.StatusOK || strings.Contains(string(data), "Redirecting to ") || !strings.Contains(string(data), `"error"`) {
		t.Fatalf("disabled redirect pull = %d %s", resp.StatusCode, data)
	}
}

// Keep unused imports check clean if helper builds are added later.
var (
	_ = exec.Command
	_ = filepath.Join
)
