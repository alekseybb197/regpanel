package registry

import (
	"strings"
	"testing"
)

func TestParseImageSource(t *testing.T) {
	cases := []struct {
		in, url, repo, ref, pullHost, name string
	}{
		// Короткое имя — официальный образ Docker Hub.
		{"nginx:1.25", "https://registry-1.docker.io", "library/nginx", "1.25", "docker.io", "registry-1.docker.io"},
		// Одно слово без тега.
		{"redis", "https://registry-1.docker.io", "library/redis", "latest", "docker.io", "registry-1.docker.io"},
		// namespace/name — Docker Hub без library/.
		{"bitnami/redis", "https://registry-1.docker.io", "bitnami/redis", "latest", "docker.io", "registry-1.docker.io"},
		// Явный docker.io.
		{"docker.io/bitnami/redis:7", "https://registry-1.docker.io", "bitnami/redis", "7", "docker.io", "registry-1.docker.io"},
		// Внешний реестр с доменом.
		{"ghcr.io/owner/app:1", "https://ghcr.io", "owner/app", "1", "ghcr.io", "ghcr.io"},
		// Хост с портом.
		{"registry.corp:5000/app@sha256:" + strings.Repeat("a", 64), "https://registry.corp:5000", "app", "sha256:" + strings.Repeat("a", 64), "registry.corp:5000", "registry.corp:5000"},
		// localhost — http по умолчанию.
		{"localhost:5000/app:1", "http://localhost:5000", "app", "1", "localhost:5000", "localhost:5000"},
		{"127.0.0.1:5000/app", "http://127.0.0.1:5000", "app", "latest", "127.0.0.1:5000", "127.0.0.1:5000"},
		// Полный URL.
		{"https://mirror.corp/base/centos:8", "https://mirror.corp", "base/centos", "8", "mirror.corp", "mirror.corp"},
		{"http://insecure.corp:8443/team/app:2", "http://insecure.corp:8443", "team/app", "2", "insecure.corp:8443", "insecure.corp:8443"},
	}
	for _, c := range cases {
		s, err := ParseImageSource(c.in)
		if err != nil {
			t.Fatalf("%q: %v", c.in, err)
		}
		if s.URL != c.url || s.Repo != c.repo || s.Ref != c.ref || s.PullHost != c.pullHost || s.Name != c.name {
			t.Errorf("%q = {URL:%q Repo:%q Ref:%q PullHost:%q Name:%q}, want {%q %q %q %q %q}",
				c.in, s.URL, s.Repo, s.Ref, s.PullHost, s.Name, c.url, c.repo, c.ref, c.pullHost, c.name)
		}
	}
}

func TestParseImageSourceErrors(t *testing.T) {
	for _, in := range []string{
		"",
		"   ",
		"ftp://host/app:1",
		"https://u:p@host/app:1",
		"https://host/app:1?x=1",
		"https://host/app:1#frag",
		"registry..corp/app",
		"ghcr.io/UPPER/app",
		"ghcr.io/owner/app@sha256:",  // неполный digest
		"ghcr.io/owner/app:bad_tag!", // недопустимый тег
	} {
		if _, err := ParseImageSource(in); err == nil {
			t.Errorf("%q: expected error", in)
		}
	}
}
