package dockerfile

import (
	"fmt"
	"slices"
	"strings"
	"testing"

	"github.com/quasidock/quasidock/internal/oci"
)

func TestConvertPHPFamilyStreams(t *testing.T) {
	for _, tc := range []struct {
		name, dockerfile string
		tools            map[string]string
		want             []string
	}{
		{"cli", "FROM docker.io/library/php:8.4-cli-alpine3.24\nRUN docker-php-ext-install bcmath", nil, []string{"php:8.4-cli"}},
		{"fpm", "FROM php:8.5-fpm-bookworm AS web\nFROM web\nRUN php-fpm -t", nil, []string{"php:8.5-fpm"}},
		{"apt", "FROM debian:bookworm\nRUN apt-get update && apt-get install -y php-cli composer git build-essential && composer --version", nil, []string{"composer:2"}},
		{"phar", "FROM php:8.4-cli\nRUN apt install -y composer && composer --version", map[string]string{"composer": "composer:2.11"}, []string{"php:8.4-cli", "composer:2.11"}},
		{"override", "FROM composer:2\nRUN composer --version", map[string]string{"php": "php:8.4-cli"}, []string{"composer:2", "php:8.4-cli"}},
		{"inherited composer", "FROM composer:2 AS composer\nFROM composer\nRUN apt install composer", map[string]string{"php": "php:8.4-cli"}, []string{"composer:2", "php:8.4-cli"}},
		{"mixed", "FROM node:24 AS assets\nCOPY ./site.js /app/site.js\nFROM php:8.4-cli\nCOPY --from=assets /app/site.js /var/www/site.js", nil, []string{"php:8.4-cli"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var requests []string
			opts := options(t)
			opts.Tools = tc.tools
			opts.resolveExact = func(ref string) (MSYS2Base, error) {
				if !slices.Contains(requests, ref) {
					requests = append(requests, ref)
				}
				id, _, _ := strings.Cut(ref, ":")
				cfg := oci.AppConfig{ID: id, Rootfs: oci.RootfsMSYS2, Entrypoint: []string{"/usr/local/bin/php"}}
				if id == "composer" {
					cfg.Workdir = "/app"
					cfg.Entrypoint = []string{"/usr/local/bin/docker-composer-entrypoint"}
					cfg.Cmd = []string{"composer"}
					cfg.Env = map[string]string{"COMPOSER_HOME": "/tmp/composer"}
				}
				if strings.Contains(ref, "fpm") {
					cfg.Env = map[string]string{"PHP_FPM_LISTEN": "127.0.0.1:${listen:fpm}"}
					cfg.Permissions.Services = []oci.Service{{Name: "fpm", Port: 9000}}
					cfg.Path = []string{"/usr/local/sbin", "/usr/local/bin", "/usr/bin"}
				}
				return MSYS2Base{Config: cfg, Rootfs: cfg.Rootfs, Reference: "localhost:5000/" + id + "@sha256:" + strings.Repeat("b", 64)}, nil
			}
			r, err := Convert([]byte(tc.dockerfile), opts, &fakeResolver{})
			if err != nil || !slices.Equal(requests, tc.want) {
				t.Fatalf("resolved %v, want %v: %v, %+v", requests, tc.want, err, r.Diagnostics)
			}
			for _, d := range r.Diagnostics {
				if strings.Contains(d.Message, "unused override") {
					t.Fatal(d.Message)
				}
			}
			if r.Recipe.Rootfs != oci.RootfsMSYS2 {
				t.Fatalf("rootfs = %q", r.Recipe.Rootfs)
			}
			if tc.name == "fpm" {
				if len(r.Recipe.Permissions.Services) != 1 || r.Recipe.Env["PHP_FPM_LISTEN"] != "127.0.0.1:${listen:fpm}" {
					t.Fatalf("lost FPM runtime settings: %+v", r.Recipe)
				}
				run := r.Recipe.Stages[len(r.Recipe.Stages)-1]
				if run.Env["PHP_FPM_LISTEN"] != "127.0.0.1:9000" {
					t.Fatalf("FPM build environment: %v", run.Env)
				}
				if !strings.Contains(run.Build[0], "PATH=/usr/local/sbin:/usr/local/bin:") {
					t.Fatalf("FPM build command omitted image PATH: %q", run.Build[0])
				}
			}
			if tc.name == "phar" || tc.name == "override" {
				if len(r.Recipe.Builds) != 1 || r.Recipe.Stages[1].Sources[0].Build.Paths[0] != "usr/local/bin/composer" {
					t.Fatalf("missing Composer executable: %+v", r.Recipe)
				}
			}
			if tc.name == "override" && (r.Recipe.Workdir != "/app" || r.Recipe.Env["COMPOSER_HOME"] != "/tmp/composer" || !slices.Equal(r.Recipe.Cmd, []string{"composer"})) {
				t.Fatalf("PHP override lost Composer startup settings: %+v", r.Recipe)
			}
		})
	}
}

func TestConvertUnavailablePHPStream(t *testing.T) {
	opts := options(t)
	opts.resolveExact = func(ref string) (MSYS2Base, error) {
		if ref != "php:8.3-fpm" {
			t.Fatalf("substituted %s for requested stream", ref)
		}
		return MSYS2Base{}, fmt.Errorf("missing %s", ref)
	}
	r, err := Convert([]byte("FROM php:8.3-fpm"), opts, &fakeResolver{})
	if err == nil || !strings.Contains(fmt.Sprint(r.Diagnostics), "missing php:8.3-fpm") {
		t.Fatalf("expected missing stream diagnostic: %v, %+v", err, r)
	}
}
