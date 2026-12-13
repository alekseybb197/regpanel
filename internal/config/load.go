package config

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/alekseybb197/regpanel/internal/yamlite"
)

// Loaded — результат загрузки: конфигурация и все файлы, от которых она зависит.
type Loaded struct {
	Config *Config
	// Sources — YAML-файлы в порядке применения.
	Sources []string
	// Files — все файлы, влияющие на конфигурацию (YAML, секреты, сертификаты, CA).
	Files []string
	// Digest — отпечаток содержимого Files на момент загрузки.
	Digest string
	hashes map[string]string
}

// maxConfigFileSize защищает от случайной подачи огромного файла.
const maxConfigFileSize = 4 << 20

// ResolvePaths превращает список путей (файлы и каталоги) в упорядоченный список YAML-файлов.
// Каталоги читаются нерекурсивно, берутся *.yaml и *.yml в лексикографическом порядке,
// скрытые файлы (в т.ч. служебные "..data" Kubernetes ConfigMap) пропускаются.
func ResolvePaths(paths []string) ([]string, error) {
	var out []string
	for _, p := range paths {
		st, err := os.Stat(p)
		if err != nil {
			return nil, err
		}
		if !st.IsDir() {
			out = append(out, p)
			continue
		}
		entries, err := os.ReadDir(p)
		if err != nil {
			return nil, err
		}
		var names []string
		for _, e := range entries {
			n := e.Name()
			if strings.HasPrefix(n, ".") {
				continue
			}
			ext := strings.ToLower(filepath.Ext(n))
			if ext != ".yaml" && ext != ".yml" {
				continue
			}
			full := filepath.Join(p, n)
			if fi, err := os.Stat(full); err != nil || fi.IsDir() {
				continue
			}
			names = append(names, full)
		}
		sort.Strings(names)
		out = append(out, names...)
	}
	if len(out) == 0 {
		return nil, errors.New("no configuration files found")
	}
	return out, nil
}

// Load читает, сливает, проверяет конфигурацию и подгружает секреты из файлов.
func Load(paths []string) (*Loaded, error) {
	files, err := ResolvePaths(paths)
	if err != nil {
		return nil, err
	}
	var root *yamlite.Node
	hashes := map[string]string{}
	for _, f := range files {
		data, err := readLimited(f)
		if err != nil {
			return nil, err
		}
		hashes[f] = hashBytes(data)
		n, err := yamlite.Parse(data)
		if err != nil {
			return nil, fmt.Errorf("%s: %w", f, err)
		}
		if n.Kind != yamlite.NullNode && n.Kind != yamlite.MapNode {
			return nil, fmt.Errorf("%s: top level must be a mapping", f)
		}
		root = yamlite.Merge(root, n, map[string]bool{"registries": true, "server.auth.basic.users": true})
	}
	l, err := FromNode(root, files)
	if err != nil {
		return nil, err
	}
	// Отпечаток строится по фактически прочитанным байтам: изменение файла между
	// чтением и запуском watcher-а не будет пропущено.
	for f, h := range hashes {
		l.hashes[f] = h
	}
	l.Digest = digestOf(l.hashes)
	return l, nil
}

// LoadBytes — загрузка из одного буфера (тесты, CLI без файла).
func LoadBytes(data []byte) (*Loaded, error) {
	n, err := yamlite.Parse(data)
	if err != nil {
		return nil, err
	}
	return FromNode(n, nil)
}

// FromNode декодирует дерево и завершает загрузку.
func FromNode(root *yamlite.Node, sources []string) (*Loaded, error) {
	cfg := &Config{}
	if root != nil {
		if err := yamlite.Decode(root, cfg, yamlite.Options{KnownFieldsOnly: true, Expand: ExpandEnv}); err != nil {
			return nil, err
		}
	}
	return Finalize(cfg, sources)
}

// Finalize применяет значения по умолчанию, валидирует и читает файлы секретов.
func Finalize(cfg *Config, sources []string) (*Loaded, error) {
	cfg.ApplyDefaults()
	if err := cfg.Validate(); err != nil {
		return nil, err
	}
	l := &Loaded{Config: cfg, Sources: sources, hashes: map[string]string{}}
	l.Files = append(l.Files, sources...)
	readSecret := func(path, what string) (string, error) {
		l.Files = append(l.Files, path)
		b, err := readLimited(path)
		if err != nil {
			return "", fmt.Errorf("%s: %w", what, err)
		}
		l.hashes[path] = hashBytes(b)
		return strings.TrimRight(string(b), "\r\n"), nil
	}
	var err error
	for i := range cfg.Server.Auth.Basic.Users {
		u := &cfg.Server.Auth.Basic.Users[i]
		if u.PasswordFile != "" {
			if u.Password, err = readSecret(u.PasswordFile, "server.auth.basic.users["+u.Username+"].passwordFile"); err != nil {
				return nil, err
			}
			if u.Password == "" {
				return nil, fmt.Errorf("password file %s is empty", u.PasswordFile)
			}
		}
	}
	for i := range cfg.Registries {
		r := &cfg.Registries[i]
		if r.PasswordFile != "" {
			if r.Password, err = readSecret(r.PasswordFile, "registries["+r.Name+"].passwordFile"); err != nil {
				return nil, err
			}
		}
		if r.TokenFile != "" {
			if r.Token, err = readSecret(r.TokenFile, "registries["+r.Name+"].tokenFile"); err != nil {
				return nil, err
			}
		}
		if ca := r.ContainerAPI; ca != nil {
			if ca.TokenFile != "" {
				if ca.Token, err = readSecret(ca.TokenFile, "registries["+r.Name+"].containerAPI.tokenFile"); err != nil {
					return nil, err
				}
			}
			if ca.IAM != nil && ca.IAM.PasswordFile != "" {
				if ca.IAM.Password, err = readSecret(ca.IAM.PasswordFile, "registries["+r.Name+"].containerAPI.iam.passwordFile"); err != nil {
					return nil, err
				}
			}
		}
		if r.CAFile != "" {
			l.Files = append(l.Files, r.CAFile)
			l.hashes[r.CAFile] = fileHash(r.CAFile)
		}
	}
	if t := cfg.Server.TLS; t.Enabled && t.CertFile != "" {
		l.Files = append(l.Files, t.CertFile, t.KeyFile)
		l.hashes[t.CertFile] = fileHash(t.CertFile)
		l.hashes[t.KeyFile] = fileHash(t.KeyFile)
	}
	l.Digest = digestOf(l.hashes)
	return l, nil
}

func readLimited(path string) ([]byte, error) {
	f, err := os.Open(path)
	if err != nil {
		return nil, err
	}
	defer f.Close()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if st.Size() > maxConfigFileSize {
		return nil, fmt.Errorf("%s: file too large (%d bytes)", path, st.Size())
	}
	return os.ReadFile(path)
}

// ExpandEnv подставляет переменные окружения: ${VAR}, ${VAR:-default}; "$$" → "$".
// Неопределённая переменная без значения по умолчанию — ошибка (защита от молчаливо
// пустых паролей). Одиночный "$" без "{" оставляется как есть.
func ExpandEnv(s string) (string, error) {
	if !strings.Contains(s, "$") {
		return s, nil
	}
	var b strings.Builder
	for i := 0; i < len(s); i++ {
		c := s[i]
		if c != '$' || i+1 >= len(s) {
			b.WriteByte(c)
			continue
		}
		switch s[i+1] {
		case '$':
			b.WriteByte('$')
			i++
		case '{':
			end := strings.IndexByte(s[i+2:], '}')
			if end < 0 {
				return "", fmt.Errorf("unterminated ${ in %q", s)
			}
			expr := s[i+2 : i+2+end]
			name, def, hasDef := strings.Cut(expr, ":-")
			if !validEnvName(name) {
				return "", fmt.Errorf("invalid variable name %q", name)
			}
			v, ok := os.LookupEnv(name)
			switch {
			case ok && v != "":
				b.WriteString(v)
			case hasDef:
				b.WriteString(def)
			case ok:
			default:
				return "", fmt.Errorf("environment variable %s is not set", name)
			}
			i += 2 + end
		default:
			b.WriteByte(c)
		}
	}
	return b.String(), nil
}

func validEnvName(n string) bool {
	if n == "" {
		return false
	}
	for i, c := range n {
		if c == '_' || (c >= 'A' && c <= 'Z') || (c >= 'a' && c <= 'z') || (i > 0 && c >= '0' && c <= '9') {
			continue
		}
		return false
	}
	return true
}

// fileHash — хеш содержимого файла или маркер ошибки чтения.
func fileHash(p string) string {
	b, err := readLimited(p)
	if err != nil {
		if errors.Is(err, fs.ErrNotExist) {
			return "!missing"
		}
		return "!error"
	}
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func hashBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

// digestOf сворачивает набор path→hash в один отпечаток (порядок не важен).
func digestOf(set map[string]string) string {
	keys := make([]string, 0, len(set))
	for k := range set {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	h := sha256.New()
	for _, k := range keys {
		fmt.Fprintf(h, "%s\x00%s\n", k, set[k])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// DiskDigest вычисляет текущий отпечаток на диске: состав каталогов из paths,
// содержимое найденных YAML-файлов и дополнительных файлов (секреты, сертификаты).
func DiskDigest(paths []string, l *Loaded) string {
	set := map[string]string{}
	files, err := ResolvePaths(paths)
	if err != nil {
		set["!resolve"] = err.Error()
	}
	for _, f := range files {
		set[f] = fileHash(f)
	}
	for _, f := range l.extra() {
		set[f] = fileHash(f)
	}
	return digestOf(set)
}

// extra — файлы, не являющиеся YAML-источниками.
func (l *Loaded) extra() []string {
	src := map[string]bool{}
	for _, s := range l.Sources {
		src[s] = true
	}
	var out []string
	for _, f := range l.Files {
		if !src[f] {
			out = append(out, f)
		}
	}
	return out
}
