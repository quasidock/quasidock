package dockerfile

import (
	"path/filepath"
	"strings"
	"testing"

	"github.com/quasidock/quasidock/internal/oci"
	"github.com/quasidock/quasidock/internal/recipe"
)

func fakeMSYS2Resolver(t *testing.T) func(string) (MSYS2Base, error) {
	t.Helper()
	digestBase := "sha256:" + strings.Repeat("a", 64)
	digestMin := "sha256:" + strings.Repeat("b", 64)
	return func(base string) (MSYS2Base, error) {
		switch strings.ToLower(base) {
		case "msys2-base", "ubuntu", "debian":
			return MSYS2Base{
				Reference: "msys2-base@" + digestBase,
				Rootfs:    oci.RootfsMSYS2,
				Config: oci.AppConfig{
					ID:         "msys2-base",
					Version:    "20261120",
					Rootfs:     oci.RootfsMSYS2,
					Entrypoint: []string{"/usr/bin/bash"},
					Path:       []string{"usr/bin"},
				},
			}, nil
		case "msys2-minimal":
			return MSYS2Base{
				Reference: "msys2-minimal@" + digestMin,
				Rootfs:    oci.RootfsMSYS2,
				Config: oci.AppConfig{
					ID:         "msys2-minimal",
					Version:    "3.6.12-1",
					Rootfs:     oci.RootfsMSYS2,
					Entrypoint: []string{"/usr/bin/bash"},
					Path:       []string{"usr/bin"},
				},
			}, nil
		default:
			t.Fatalf("unexpected base %q", base)
			return MSYS2Base{}, nil
		}
	}
}

func TestCompileMSYS2SingleStageAndHeredoc(t *testing.T) {
	dir := t.TempDir()
	df := filepath.Join(dir, "Dockerfile")
	src := `# syntax=docker/dockerfile:1
FROM msys2-base
ARG GREETING=hello
ENV APP_MODE=prod
ENV PATH="/opt/bin:${PATH}"
WORKDIR /app
COPY hello.txt /app/hello.txt
RUN for i in 1 2 3; do echo "$GREETING-$i"; done > /etc/greetings.txt
RUN <<EOF
set -eu
cat <<'INNER' > /app/config.ini
mode=prod
INNER
EOF
RUN ["/usr/bin/chmod", "+x", "/app/hello.txt"]
CMD ["/app/run.exe", "--ok"]
`
	res, err := CompileMSYS2([]byte(src), MSYS2Options{
		Context:     dir,
		Dockerfile:  df,
		ID:          "my-app",
		ResolveBase: fakeMSYS2Resolver(t),
	})
	if err != nil {
		t.Fatalf("CompileMSYS2: %v", err)
	}
	r := res.Recipe
	if r.Rootfs != oci.RootfsMSYS2 {
		t.Fatalf("expected rootfs msys2, got %q", r.Rootfs)
	}
	if r.Workdir != "/app" {
		t.Fatalf("expected workdir /app, got %q", r.Workdir)
	}
	if r.Env["APP_MODE"] != "prod" {
		t.Fatalf("expected APP_MODE=prod, got %v", r.Env)
	}
	if _, hasArg := r.Env["GREETING"]; hasArg {
		t.Fatalf("ARG GREETING leaked into final image Env")
	}
	if _, hasPath := r.Env["PATH"]; hasPath {
		t.Fatalf("PATH should be translated into recipe.Path, not raw Env")
	}
	if len(r.Path) < 2 || r.Path[0] != "opt/bin" || r.Path[1] != "usr/bin" {
		t.Fatalf("unexpected recipe.Path: %v", r.Path)
	}
	if len(r.Entrypoint) != 0 || len(r.Cmd) != 2 || r.Cmd[0] != "/app/run.exe" || r.Cmd[1] != "--ok" {
		t.Fatalf("expected CMD to populate Cmd without wrapping in bash, got entrypoint=%v cmd=%v", r.Entrypoint, r.Cmd)
	}

	var runStages []recipe.Stage
	for _, st := range r.Stages {
		if st.Shell == recipe.ShellMSYS2 {
			runStages = append(runStages, st)
		}
	}
	if len(runStages) != 3 {
		t.Fatalf("expected 3 MSYS2 RUN stages, got %d", len(runStages))
	}
	if runStages[0].Env["GREETING"] != "hello" || runStages[0].Workdir != "/app" || !runStages[0].Network {
		t.Fatalf("unexpected run stage 0: %+v", runStages[0])
	}
	if !strings.Contains(runStages[0].Build[0], `export PATH=/opt/bin:"$PATH"`) {
		t.Fatalf("expected custom PATH export in run stage 0: %q", runStages[0].Build[0])
	}
	if !strings.Contains(runStages[1].Build[0], "mode=prod") {
		t.Fatalf("expected heredoc body in run stage 1: %q", runStages[1].Build[0])
	}
	if !strings.Contains(runStages[2].Build[0], "/usr/bin/chmod +x /app/hello.txt") {
		t.Fatalf("expected exec-form RUN in run stage 2: %q", runStages[2].Build[0])
	}
}

func TestCompileMSYS2MultiStageToScratchAndMinimal(t *testing.T) {
	dir := t.TempDir()
	df := filepath.Join(dir, "Dockerfile")
	src := `FROM msys2-base AS builder
WORKDIR /src
COPY main.c /src/main.c
RUN echo built > /src/hello.exe

FROM scratch
COPY --from=builder /src/hello.exe /hello.exe
ENTRYPOINT ["/hello.exe"]
`
	res, err := CompileMSYS2([]byte(src), MSYS2Options{
		Context:     dir,
		Dockerfile:  df,
		ResolveBase: fakeMSYS2Resolver(t),
	})
	if err != nil {
		t.Fatalf("CompileMSYS2 scratch multi-stage: %v", err)
	}
	r := res.Recipe
	if r.Rootfs != "" {
		t.Fatalf("expected scratch final stage to have empty rootfs, got %q", r.Rootfs)
	}
	if len(r.Builds) != 1 || r.Builds[0].Rootfs != oci.RootfsMSYS2 {
		t.Fatalf("expected 1 MSYS2 build unit, got %+v", r.Builds)
	}
	if len(r.Entrypoint) != 1 || r.Entrypoint[0] != "hello.exe" {
		t.Fatalf("expected scratch entrypoint hello.exe, got %v", r.Entrypoint)
	}

	srcMinimal := `FROM msys2-base AS builder
WORKDIR /src
RUN echo ok > /src/app.sh

FROM msys2-minimal
COPY --from=builder /src/app.sh /usr/local/bin/app.sh
CMD sh /usr/local/bin/app.sh
`
	res2, err := CompileMSYS2([]byte(srcMinimal), MSYS2Options{
		Context:     dir,
		Dockerfile:  df,
		ResolveBase: fakeMSYS2Resolver(t),
	})
	if err != nil {
		t.Fatalf("CompileMSYS2 minimal multi-stage: %v", err)
	}
	if res2.Recipe.Rootfs != oci.RootfsMSYS2 {
		t.Fatalf("expected msys2 rootfs")
	}
	if len(res2.Recipe.Entrypoint) != 0 || len(res2.Recipe.Cmd) != 3 || res2.Recipe.Cmd[0] != "/usr/bin/sh" || res2.Recipe.Cmd[1] != "-c" {
		t.Fatalf("expected shell-form CMD -> Cmd=[/usr/bin/sh -c ...], got entrypoint=%v cmd=%v", res2.Recipe.Entrypoint, res2.Recipe.Cmd)
	}
}

func TestCompileMSYS2InheritsBaseServicesAndNetwork(t *testing.T) {
	dir := t.TempDir()
	df := filepath.Join(dir, "Dockerfile")
	src := `FROM php-fpm
COPY index.php /var/www/html/index.php
`
	digestFPM := "sha256:" + strings.Repeat("c", 64)
	res, err := CompileMSYS2([]byte(src), MSYS2Options{
		Context:    dir,
		Dockerfile: df,
		ID:         "my-fpm-app",
		ResolveBase: func(base string) (MSYS2Base, error) {
			if base != "php:fpm" {
				t.Fatalf("legacy php-fpm name should select php:fpm, got %s", base)
			}
			return MSYS2Base{
				Reference: "php@" + digestFPM,
				Rootfs:    oci.RootfsMSYS2,
				Config: oci.AppConfig{
					ID:         "php",
					Version:    "8.5.13-fpm",
					Rootfs:     oci.RootfsMSYS2,
					Workdir:    "/var/www/html",
					Entrypoint: []string{"/usr/local/bin/docker-php-entrypoint"},
					Cmd:        []string{"php-fpm"},
					Path:       []string{"usr/local/sbin", "usr/local/bin", "usr/bin"},
					Env:        map[string]string{"PHP_FPM_LISTEN": "127.0.0.1:${listen:fpm}"},
					Permissions: oci.Permissions{
						Sandbox:  oci.SandboxLow,
						Network:  true,
						Services: []oci.Service{{Name: "fpm", Port: 9000}},
					},
				},
			}, nil
		},
	})
	if err != nil {
		t.Fatalf("CompileMSYS2 php-fpm child: %v", err)
	}
	r := res.Recipe
	if !r.Permissions.Network {
		t.Fatal("expected inherited network=true")
	}
	if len(r.Permissions.Services) != 1 || r.Permissions.Services[0].Name != "fpm" || r.Permissions.Services[0].Port != 9000 {
		t.Fatalf("expected inherited fpm:9000 service, got %+v", r.Permissions.Services)
	}
	if r.Env["PHP_FPM_LISTEN"] != "127.0.0.1:${listen:fpm}" {
		t.Fatalf("expected inherited PHP_FPM_LISTEN, got %v", r.Env)
	}
	if r.Workdir != "/var/www/html" {
		t.Fatalf("expected inherited workdir /var/www/html, got %q", r.Workdir)
	}
}

func TestCompileMSYS2UserDirectiveAndInheritance(t *testing.T) {
	dir := t.TempDir()
	df := filepath.Join(dir, "Dockerfile")
	src := `FROM msys2-minimal AS base
ARG APP_USER=appuser
RUN useradd -m $APP_USER
USER $APP_USER:staff
RUN whoami > /home/appuser/who.txt

FROM base AS child
COPY --chown=www-data:www-data hello.txt /home/appuser/hello.txt
RUN id > /home/appuser/id.txt
USER 1001:1001
CMD ["id"]
`
	res, err := CompileMSYS2([]byte(src), MSYS2Options{
		Context:     dir,
		Dockerfile:  df,
		ID:          "user-app",
		ResolveBase: fakeMSYS2Resolver(t),
	})
	if err != nil {
		t.Fatalf("CompileMSYS2: %v", err)
	}
	r := res.Recipe
	if r.User != "1001:1001" {
		t.Fatalf("final recipe User = %q, want 1001:1001", r.User)
	}
	// Base unit should have first RUN as default ("") and second RUN as "appuser:staff".
	if len(r.Builds) != 1 {
		t.Fatalf("expected 1 build unit, got %d", len(r.Builds))
	}
	var baseRuns []recipe.Stage
	for _, st := range r.Builds[0].Stages {
		if st.Shell == recipe.ShellMSYS2 {
			baseRuns = append(baseRuns, st)
		}
	}
	if len(baseRuns) != 2 || baseRuns[0].User != "" || baseRuns[1].User != "appuser:staff" {
		t.Fatalf("unexpected base run users: %+v", baseRuns)
	}
	// Child stage inherits "appuser:staff" for its RUN before switching to "1001:1001".
	var childRuns []recipe.Stage
	for _, st := range r.Stages {
		if st.Shell == recipe.ShellMSYS2 {
			childRuns = append(childRuns, st)
		}
	}
	if len(childRuns) != 1 || childRuns[0].User != "appuser:staff" {
		t.Fatalf("unexpected child run users: %+v", childRuns)
	}

	// Invalid USER syntax fails compilation.
	badSrc := "FROM msys2-minimal\nUSER :1000\nCMD [\"id\"]\n"
	if _, err := CompileMSYS2([]byte(badSrc), MSYS2Options{Context: dir, Dockerfile: df, ResolveBase: fakeMSYS2Resolver(t)}); err == nil {
		t.Fatal("expected invalid USER :1000 to fail compilation")
	}

	// USER in FROM scratch is noted and ignored without failing schema validation.
	scratchSrc := "FROM msys2-base AS b\nRUN echo x > /app.exe\nFROM scratch\nCOPY --from=b /app.exe /app.exe\nUSER 1000\nENTRYPOINT [\"/app.exe\"]\n"
	scratchRes, err := CompileMSYS2([]byte(scratchSrc), MSYS2Options{Context: dir, Dockerfile: df, ResolveBase: fakeMSYS2Resolver(t)})
	if err != nil {
		t.Fatalf("scratch USER should warn and succeed: %v", err)
	}
	if scratchRes.Recipe.User != "" {
		t.Fatalf("scratch recipe should not carry User, got %q", scratchRes.Recipe.User)
	}
	if !strings.Contains(strings.Join(scratchRes.Notes, "\n"), "USER 1000 ignored") {
		t.Fatalf("expected scratch USER ignore note, got %v", scratchRes.Notes)
	}
}
