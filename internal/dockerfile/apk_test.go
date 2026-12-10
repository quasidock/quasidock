package dockerfile

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/quasidock/quasidock/internal/oci"
)

func TestAlpineAPKToolsAndInheritance(t *testing.T) {
	const src = `FROM docker.io/library/alpine:3.22 AS alpine
ARG PACKAGE=python3
RUN /sbin/apk --no-cache update && 'apk' add "$PACKAGE" py3-pip && python3 --version
FROM alpine AS build
RUN ["apk", "add", "--no-cache", "python3-dev", "nodejs", "npm", "go", "git", "build-base", "cmake", "ninja", "clang"]
RUN gcc /main.c -o /app
FROM scratch
COPY --from=build /app /app
CMD ["/app"]`
	opts := options(t)
	opts.StageTools = map[string]map[string]string{"alpine": {"python": "python-sdk:3.14"}}
	resolver := &fakeResolver{}
	got, err := Convert([]byte(src), opts, resolver)
	if err != nil {
		t.Fatalf("%v: %v", err, got.Diagnostics)
	}
	r := got.Recipe
	if len(r.From) != 0 || len(r.Builds) != 2 || len(r.Builds[0].From) != 1 || len(r.Builds[1].From) != 7 || r.Entrypoint[0] != "${app}/app.exe" {
		t.Fatalf("tools or copied executable leaked across stages: %+v", r)
	}
	want := []string{"python-sdk::python-sdk:3.14", "busybox::", "cmake::", "llvm-mingw::", "mingit::", "go::", "make::", "node::"}
	if !slices.Equal(resolver.calls, want) || !strings.Contains(r.Builds[1].From["python"], "/python-sdk@sha256:") {
		t.Fatalf("lookups = %v, inherited dependencies = %v", resolver.calls, r.Builds[1].From)
	}
	if text := fmt.Sprint(got.Diagnostics); !strings.Contains(text, "apk update omitted") || !strings.Contains(text, "stage alpine (0): apk package") {
		t.Fatal(text)
	}
}

func TestAlpineLanguageVersions(t *testing.T) {
	for _, tc := range []struct{ base, lookup string }{
		{"node:24-alpine3.22", "node:24:"},
		{"python:alpine3.22", "python-sdk::"},
		{"library/golang:alpine", "go::"},
	} {
		t.Run(tc.base, func(t *testing.T) {
			resolver := &fakeResolver{}
			r, err := Convert([]byte("FROM "+tc.base+"\nRUN apk add make\nCMD [\"/app.exe\"]"), options(t), resolver)
			if err != nil || !slices.Contains(resolver.calls, tc.lookup) {
				t.Fatalf("%v, %v, %v", err, r.Diagnostics, resolver.calls)
			}
		})
	}
}

func TestAlpineAPKRejections(t *testing.T) {
	for _, tc := range []struct{ base, instruction, want string }{
		{"alpine", "RUN apk add git curl", "package \"curl\""},
		{"alpine", "RUN apk add git=2", "version constraints"},
		{"alpine", "RUN apk add ./app.apk", ".apk files"},
		{"alpine", "RUN apk add --repository=x git", "unsupported apk option"},
		{"alpine", "RUN apk add --virtual .build-deps gcc", "virtual package groups"},
		{"alpine", "RUN apk del git", "operation \"del\""},
		{"alpine", "RUN apk upgrade", "operation \"upgrade\""},
		{"alpine", "RUN apk update git", "does not accept operands"},
		{"alpine", "RUN apk add", "at least one"},
		{"alpine", "RUN apk add $UNKNOWN", "individual literal"},
		{"alpine", "RUN apk add git*", "individual literal"},
		{"alpine", "RUN [\"apk\", \"add\", \"$PACKAGE\"]", "package \"$PACKAGE\""},
		{"alpine", "RUN apk add git || true", "|| or pipelines"},
		{"alpine", "RUN apk update | cat", "|| or pipelines"},
		{"alpine", "RUN false && apk add git", "gated by other commands"},
		{"alpine", "RUN apk update && true && apk add git", "gated by other commands"},
		{"alpine", "RUN /sbin/apk add git > log", "redirection"},
		{"alpine", "RUN apt install git", "Ubuntu/Debian"},
		{"ubuntu", "RUN apk add git", "only in Alpine RUN"},
		{"scratch", "RUN apk add git", "only in Alpine RUN"},
		{"alpine", "ENTRYPOINT [\"/sbin/apk\", \"update\"]", "only in Alpine RUN"},
	} {
		t.Run(tc.base+"/"+tc.instruction, func(t *testing.T) {
			resolver := &fakeResolver{}
			r, err := Convert([]byte("FROM "+tc.base+"\n"+tc.instruction+"\nCMD [\"/app.exe\"]"), options(t), resolver)
			if err == nil || r.Recipe != nil || len(resolver.calls) != 0 || !strings.Contains(fmt.Sprint(r.Diagnostics), tc.want) || !strings.Contains(fmt.Sprint(r.Diagnostics), "Dockerfile:2:") {
				t.Fatalf("expected %q at line 2: %v, %v, %v", tc.want, err, r.Diagnostics, resolver.calls)
			}
		})
	}
	for _, tc := range []struct{ from, override, want string }{
		{"alpine", "node:24", "distro bases use --tool"},
		{"alpine@sha256:" + strings.Repeat("a", 64), "", "Linux distro image digests"},
		{"alpine:", "", "valid nonempty image tag"},
	} {
		opts := options(t)
		opts.Base = tc.override
		r, err := Convert([]byte("FROM "+tc.from+"\nCMD [\"/app.exe\"]"), opts, &fakeResolver{})
		if err == nil || !strings.Contains(fmt.Sprint(r.Diagnostics), tc.want) {
			t.Fatalf("FROM %s: %v, %v", tc.from, err, r.Diagnostics)
		}
	}
}

func TestAlpinePHPAPK(t *testing.T) {
	opts := options(t)
	var refs []string
	opts.resolveExact = func(ref string) (MSYS2Base, error) {
		refs = append(refs, ref)
		id, _, _ := strings.Cut(ref, ":")
		cfg := oci.AppConfig{ID: id, Rootfs: oci.RootfsMSYS2, Entrypoint: []string{"/usr/local/bin/php-fpm"}}
		cfg.Permissions.Services = []oci.Service{{Name: "fpm", Port: 9000}}
		return MSYS2Base{Config: cfg, Rootfs: cfg.Rootfs, Reference: "localhost:5000/" + id + "@sha256:" + strings.Repeat("a", 64)}, nil
	}
	opts.StageTools = map[string]map[string]string{"child": {"composer": "composer:2.11"}}
	r, err := Convert([]byte(`FROM php:8.5-fpm-alpine3.22 AS base
ARG PACKAGE=composer
RUN ["apk", "add", "make"]
FROM base AS child
RUN echo apk > /before
RUN apk update && /sbin/apk add --no-cache "$PACKAGE" && composer --version
RUN docker-php-ext-install bcmath
FROM child
RUN apk add composer`), opts, &fakeResolver{})
	if err != nil || !slices.Equal(refs, []string{"php:8.5-fpm", "composer:2.11"}) {
		t.Fatalf("%v, refs %v, diagnostics %v", err, refs, r.Diagnostics)
	}
	if len(r.Recipe.Permissions.Services) != 1 || len(r.Recipe.Builds) != 3 || r.Recipe.Builds[0].Name != "composer-phar-1" {
		t.Fatalf("incorrect FPM or Composer configuration: %+v", r.Recipe)
	}
	stages := r.Recipe.Builds[2].Stages
	if len(stages) != 5 || !strings.Contains(stages[1].Build[0], "echo apk") || stages[2].Name != "composer-phar" || !strings.Contains(stages[3].Build[0], "true && true && composer --version") || !strings.Contains(stages[4].Build[0], "docker-php-ext-install bcmath") {
		t.Fatalf("incorrect rewrite or import order: %+v", stages)
	}
	if !strings.Contains(fmt.Sprint(r.Diagnostics), "Dockerfile:6: RUN: stage child (1): apk update omitted") {
		t.Fatal(r.Diagnostics)
	}
	opts.StageTools = nil
	for _, instruction := range []string{"RUN apk add git", "RUN apk add \"$UNKNOWN\"", "RUN true && apk add make", "CMD [\"apk\", \"update\"]"} {
		r, err := Convert([]byte("FROM php:8.5-fpm-alpine\n"+instruction), opts, &fakeResolver{})
		if err == nil || r.Recipe != nil || len(r.Diagnostics) == 0 || r.Diagnostics[len(r.Diagnostics)-1].Line != 2 {
			t.Fatalf("%s: %v, %v", instruction, err, r.Diagnostics)
		}
	}
}
