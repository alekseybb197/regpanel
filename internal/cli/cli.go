// Package cli — терминальный интерфейс regpanel: запуск сервиса и операции с реестрами.
package cli

import (
	"bufio"
	"context"
	"crypto/tls"
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"path/filepath"
	"sort"
	"strings"
	"syscall"
	"text/tabwriter"
	"time"

	"github.com/alekseybb197/regpanel/internal/config"
	"github.com/alekseybb197/regpanel/internal/registry"
	"github.com/alekseybb197/regpanel/internal/server"
	"github.com/alekseybb197/regpanel/internal/version"
)

const usage = `regpanel — веб-панель и CLI для Docker Registry (Distribution API v2)

Использование:
  regpanel [глобальные флаги] <команда> [аргументы]

Команды:
  serve                         запустить веб-панель (по умолчанию http://127.0.0.1:8080)
  registries [--ping]           список реестров из конфигурации
  repos                         каталог репозиториев
  tags <repo>                   теги репозитория
  manifest <repo[:tag|@digest]> манифест (JSON) [--platform os/arch] [-o файл]
  config <repo[:tag|@digest]>   конфигурация образа (JSON) [--platform] [-o файл]
  export <ref> -o файл.tar      выгрузить образ (docker load / OCI layout) [--platform]
  layer <repo@digest> -o файл   выгрузить слой (блоб)
  import <файл.tar> <repo:tag>  загрузить образ из архива [--platform] [--source ref]
  copy <src-ref> <dst-repo:tag> --to <реестр>  скопировать образ в другой реестр [--platform]
  pull <внешняя-ссылка> <dst-repo:tag> --to <реестр>  импортировать образ из внешнего реестра (Docker Hub, ghcr.io, приватный) [--platform]
  delete <repo:tag|repo@digest> удалить тег или манифест из реестра [-y]
  cleanup <repo> <ref>…         пакетное удаление ссылок через Container API [-y]
  gc [--untagged]               запустить сборку мусора реестра (Container API) [-y]
  mcp                           MCP-сервер для AI-агентов (stdio; JSON-RPC по stdin/stdout)
  check-config                  проверить конфигурацию
  healthcheck [--url URL]       проверить /healthz запущенного сервиса (для Docker HEALTHCHECK)
  hash-password                 PBKDF2-хеш пароля для server.auth (пароль из stdin)
  version                       версия

Глобальные флаги:
  -c, --config путь     YAML-файл или каталог (можно несколько раз; env REGPANEL_CONFIG)
  -r, --registry имя    реестр из конфигурации (по умолчанию первый)
      --url URL         разовый реестр без файла конфигурации (env REGPANEL_URL)
      --insecure        не проверять TLS-сертификат разового реестра
      --json            вывод списков в JSON
  Глобальные флаги принимаются до и после имени команды; исключение — собственный
  --url команды healthcheck.
  Учётные данные разового реестра: env REGPANEL_USERNAME, REGPANEL_PASSWORD.

Поиск конфигурации по умолчанию: ./regpanel.yaml, ~/.config/regpanel/config.yaml,
/etc/regpanel/config.yaml, /etc/regpanel/conf.d/
`

// env — источники окружения (подменяются в тестах).
type env struct {
	stdin          io.Reader
	stdout, stderr io.Writer
	getenv         func(string) string
}

type globals struct {
	configs  []string
	registry string
	url      string
	insecure bool
	json     bool
}

type multiFlag []string

func (m *multiFlag) String() string     { return strings.Join(*m, ",") }
func (m *multiFlag) Set(v string) error { *m = append(*m, v); return nil }

// Run выполняет команду и возвращает код выхода.
func Run(ctx context.Context, args []string) int {
	return run(ctx, args, env{stdin: os.Stdin, stdout: os.Stdout, stderr: os.Stderr, getenv: os.Getenv})
}

func run(ctx context.Context, args []string, e env) int {
	g := globals{}
	fs := flag.NewFlagSet("regpanel", flag.ContinueOnError)
	fs.SetOutput(e.stderr)
	fs.Usage = func() { fmt.Fprint(e.stderr, usage) }
	var cfgs multiFlag
	fs.Var(&cfgs, "c", "")
	fs.Var(&cfgs, "config", "")
	fs.StringVar(&g.registry, "r", "", "")
	fs.StringVar(&g.registry, "registry", "", "")
	fs.StringVar(&g.url, "url", e.getenv("REGPANEL_URL"), "")
	fs.BoolVar(&g.insecure, "insecure", false, "")
	fs.BoolVar(&g.json, "json", false, "")
	if err := fs.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return 0
		}
		return 2
	}
	g.configs = cfgs
	if len(g.configs) == 0 {
		if v := e.getenv("REGPANEL_CONFIG"); v != "" {
			g.configs = filepath.SplitList(v)
		}
	}
	rest := fs.Args()
	if len(rest) == 0 {
		fmt.Fprint(e.stderr, usage)
		return 2
	}
	cmd, cargs := rest[0], rest[1:]
	cargs, peeled := peelGlobals(cmd, cargs)
	if len(peeled) > 0 {
		// stdlib flag разбирает флаги только до первого позиционного аргумента,
		// поэтому глобальные флаги после команды вычёсываются и применяются
		// этим же FlagSet повторно (значение после команды перекрывает предкомандное).
		if err := fs.Parse(peeled); err != nil {
			if errors.Is(err, flag.ErrHelp) {
				return 0
			}
			return 2
		}
		g.configs = cfgs
	}
	var err error
	switch cmd {
	case "serve":
		err = cmdServe(ctx, g, cargs, e)
	case "registries":
		err = cmdRegistries(ctx, g, cargs, e)
	case "repos", "catalog":
		err = cmdRepos(ctx, g, cargs, e)
	case "tags":
		err = cmdTags(ctx, g, cargs, e)
	case "manifest":
		err = cmdManifest(ctx, g, cargs, e, false)
	case "config":
		err = cmdManifest(ctx, g, cargs, e, true)
	case "export":
		err = cmdExport(ctx, g, cargs, e)
	case "layer", "blob":
		err = cmdLayer(ctx, g, cargs, e)
	case "import", "push":
		err = cmdImport(ctx, g, cargs, e)
	case "copy", "cp":
		err = cmdCopy(ctx, g, cargs, e)
	case "pull":
		err = cmdPull(ctx, g, cargs, e)
	case "delete", "rm":
		err = cmdDelete(ctx, g, cargs, e)
	case "cleanup":
		err = cmdCleanup(ctx, g, cargs, e)
	case "gc":
		err = cmdGC(ctx, g, cargs, e)
	case "mcp":
		err = cmdMCP(ctx, g, cargs, e)
	case "check-config":
		err = cmdCheck(g, e)
	case "healthcheck":
		err = cmdHealthcheck(ctx, g, cargs, e)
	case "hash-password":
		err = cmdHash(cargs, e)
	case "version", "--version":
		fmt.Fprintln(e.stdout, version.String())
	case "help", "-h", "--help":
		fmt.Fprint(e.stdout, usage)
	default:
		fmt.Fprintf(e.stderr, "неизвестная команда %q\n\n%s", cmd, usage)
		return 2
	}
	if err != nil {
		fmt.Fprintf(e.stderr, "ошибка: %v\n", err)
		var ue usageError
		if errors.As(err, &ue) {
			return 2
		}
		return 1
	}
	return 0
}

type usageError struct{ msg string }

func (u usageError) Error() string { return u.msg }

// peelGlobals извлекает глобальные флаги из аргументов после имени команды.
// Известные имена/алиасы глобальных флагов встречаются и среди флагов подкоманд
// (у healthcheck свой --url), поэтому cmd исключает такие коллизии.
// Возвращаются только сами флаги; позиционные аргументы остаются на месте.
func peelGlobals(cmd string, args []string) (rest, peeled []string) {
	names := map[string]bool{"c": true, "config": true, "r": true, "registry": true, "json": true, "insecure": true}
	if cmd != "healthcheck" {
		names["url"] = true
	}
	bools := map[string]bool{"json": true, "insecure": true}
	for i := 0; i < len(args); i++ {
		a := args[i]
		rest0, value, hasValue := strings.Cut(a, "=")
		if !hasValue {
			value = ""
		}
		name, ok := strings.CutPrefix(rest0, "--")
		if !ok {
			name, ok = strings.CutPrefix(rest0, "-")
		}
		if !ok || name == "" || strings.HasPrefix(name, "-") || !names[name] {
			rest = append(rest, a) // позиционный аргумент или флаг подкоманды
			continue
		}
		if value == "" && !bools[name] {
			if i+1 >= len(args) {
				rest = append(rest, a) // не хватает значения — ошибка отдастся fs.Parse ниже
				continue
			}
			i++
			value = args[i]
			peeled = append(peeled, a, value)
			continue
		}
		peeled = append(peeled, a)
	}
	return rest, peeled
}

func usagef(f string, a ...any) error { return usageError{fmt.Sprintf(f, a...)} }

// parse разбирает флаги подкоманды, допуская позиционные аргументы между флагами.
func parse(fs *flag.FlagSet, args []string, e env) ([]string, error) {
	fs.SetOutput(e.stderr)
	var pos []string
	for {
		if err := fs.Parse(args); err != nil {
			return nil, usageError{err.Error()}
		}
		if fs.NArg() == 0 {
			return pos, nil
		}
		pos = append(pos, fs.Arg(0))
		args = fs.Args()[1:]
	}
}

// --- конфигурация -------------------------------------------------------------

func defaultConfigPaths(getenv func(string) string) []string {
	cands := []string{"regpanel.yaml"}
	if x := getenv("XDG_CONFIG_HOME"); x != "" {
		cands = append(cands, filepath.Join(x, "regpanel", "config.yaml"))
	} else if h, err := os.UserHomeDir(); err == nil {
		cands = append(cands, filepath.Join(h, ".config", "regpanel", "config.yaml"))
	}
	cands = append(cands, "/etc/regpanel/config.yaml", "/etc/regpanel/conf.d")
	for _, c := range cands {
		if _, err := os.Stat(c); err == nil {
			return []string{c}
		}
	}
	return nil
}

// loadConfig возвращает конфигурацию и пути для отслеживания (пусто — без файлов).
func loadConfig(g globals, e env) (*config.Loaded, []string, error) {
	paths := g.configs
	if len(paths) == 0 {
		paths = defaultConfigPaths(e.getenv)
	}
	var l *config.Loaded
	var err error
	if len(paths) > 0 {
		if l, err = config.Load(paths); err != nil {
			return nil, nil, err
		}
	}
	if g.url == "" {
		if l == nil {
			return nil, nil, usagef("конфигурация не найдена: укажите -c <файл> или --url <адрес реестра>")
		}
		return l, paths, nil
	}
	// Разовый реестр из --url добавляется к конфигурации (или образует её).
	cfg := &config.Config{}
	if l != nil {
		c := *l.Config
		c.Registries = append([]config.Registry(nil), l.Config.Registries...)
		cfg = &c
	}
	name := "cli"
	if g.registry != "" {
		name = g.registry
	}
	for _, r := range cfg.Registries {
		if r.Name == name {
			return nil, nil, usagef("реестр %q уже есть в конфигурации, уберите --url или выберите другое имя", name)
		}
	}
	cfg.Registries = append(cfg.Registries, config.Registry{
		Name: name, URL: g.url, Username: e.getenv("REGPANEL_USERNAME"), Password: e.getenv("REGPANEL_PASSWORD"), Insecure: g.insecure,
	})
	var sources []string
	if l != nil {
		sources = l.Sources
	}
	nl, err := config.Finalize(cfg, sources)
	if err != nil {
		return nil, nil, err
	}
	// Отслеживание файлов при --url отключаем: иначе перезагрузка потеряет разовый реестр.
	return nl, nil, nil
}

func client(g globals, e env) (*registry.Client, error) {
	l, _, err := loadConfig(g, e)
	if err != nil {
		return nil, err
	}
	name := g.registry
	if g.url != "" && name == "" {
		name = "cli"
	}
	r, ok := l.Config.Registry(name)
	if !ok {
		if name == "" {
			return nil, usagef("в конфигурации нет реестров")
		}
		return nil, usagef("реестр %q не найден в конфигурации", name)
	}
	regs, _, err := server.BuildRegistries(&config.Config{Registries: []config.Registry{*r}}, "regpanel-cli/"+version.Version)
	if err != nil {
		return nil, err
	}
	return regs[r.Name], nil
}

func newLogger(cfg *config.Config, w io.Writer) (*slog.Logger, *slog.LevelVar) {
	lv := new(slog.LevelVar)
	var l slog.Level
	_ = l.UnmarshalText([]byte(cfg.Log.Level))
	lv.Set(l)
	opts := &slog.HandlerOptions{Level: lv}
	if cfg.Log.Format == "json" {
		return slog.New(slog.NewJSONHandler(w, opts)), lv
	}
	return slog.New(slog.NewTextHandler(w, opts)), lv
}

// --- команды ------------------------------------------------------------------

func cmdServe(ctx context.Context, g globals, args []string, e env) error {
	fs := flag.NewFlagSet("serve", flag.ContinueOnError)
	listen := fs.String("listen", "", "переопределить server.listen")
	if _, err := parse(fs, args, e); err != nil {
		return err
	}
	l, paths, err := loadConfig(g, e)
	if err != nil {
		return err
	}
	if *listen != "" {
		l.Config.Server.Listen = *listen
		if err := l.Config.Validate(); err != nil {
			return err
		}
		paths = nil // явное переопределение несовместимо с перечитыванием файлов
	}
	log, lv := newLogger(l.Config, e.stderr)
	slog.SetDefault(log)
	srv, err := server.New(l, server.Options{Logger: log, Level: lv, Version: version.Version})
	if err != nil {
		return err
	}
	log.Info("starting", "version", version.String(), "config", l.Sources, "registries", len(l.Config.Registries))

	ctx, stop := signal.NotifyContext(ctx, syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	if len(paths) > 0 {
		apply := func(nl *config.Loaded) error { return srv.Apply(nl) }
		if l.Config.Watch.IsEnabled() {
			w := &config.Watcher{Paths: paths, Logger: log, Apply: apply}
			go w.Run(ctx, l)
			log.Info("watching configuration", "paths", paths, "interval", l.Config.Watch.Interval)
		}
		// SIGHUP — принудительное перечитывание.
		hup := make(chan os.Signal, 1)
		signal.Notify(hup, syscall.SIGHUP)
		defer signal.Stop(hup)
		go func() {
			for {
				select {
				case <-ctx.Done():
					return
				case <-hup:
					nl, err := config.Load(paths)
					if err != nil {
						log.Error("SIGHUP reload failed", "err", err)
						continue
					}
					if err := apply(nl); err != nil {
						log.Error("SIGHUP apply failed", "err", err)
						continue
					}
					log.Info("configuration reloaded by SIGHUP")
				}
			}
		}()
	}
	return srv.Run(ctx)
}

func cmdRegistries(ctx context.Context, g globals, args []string, e env) error {
	fs := flag.NewFlagSet("registries", flag.ContinueOnError)
	doPing := fs.Bool("ping", false, "проверить доступность")
	if _, err := parse(fs, args, e); err != nil {
		return err
	}
	l, _, err := loadConfig(g, e)
	if err != nil {
		return err
	}
	regs, order, err := server.BuildRegistries(l.Config, "regpanel-cli/"+version.Version)
	if err != nil {
		return err
	}
	type row struct {
		Name     string `json:"name"`
		URL      string `json:"url"`
		ReadOnly bool   `json:"readOnly"`
		Status   string `json:"status,omitempty"`
	}
	var rows []row
	for _, n := range order {
		c := regs[n]
		r := row{Name: n, URL: c.URL(), ReadOnly: c.ReadOnly()}
		if *doPing {
			pctx, cancel := context.WithTimeout(ctx, 15*time.Second)
			if err := c.Ping(pctx); err != nil {
				r.Status = "ERROR: " + err.Error()
			} else {
				r.Status = "ok"
			}
			cancel()
		}
		rows = append(rows, r)
	}
	if g.json {
		return writeJSON(e.stdout, rows)
	}
	tw := tabwriter.NewWriter(e.stdout, 0, 4, 2, ' ', 0)
	for _, r := range rows {
		ro := ""
		if r.ReadOnly {
			ro = "read-only"
		}
		fmt.Fprintf(tw, "%s\t%s\t%s\t%s\n", r.Name, r.URL, ro, r.Status)
	}
	return tw.Flush()
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}

func printList(g globals, e env, key string, items []string) error {
	if g.json {
		if items == nil {
			items = []string{}
		}
		return writeJSON(e.stdout, map[string]any{key: items})
	}
	bw := bufio.NewWriter(e.stdout)
	for _, it := range items {
		fmt.Fprintln(bw, it)
	}
	return bw.Flush()
}

func cmdRepos(ctx context.Context, g globals, args []string, e env) error {
	if _, err := parse(flag.NewFlagSet("repos", flag.ContinueOnError), args, e); err != nil {
		return err
	}
	c, err := client(g, e)
	if err != nil {
		return err
	}
	repos, err := c.Catalog(ctx)
	if err != nil {
		return err
	}
	sort.Strings(repos)
	return printList(g, e, "repositories", repos)
}

func cmdTags(ctx context.Context, g globals, args []string, e env) error {
	pos, err := parse(flag.NewFlagSet("tags", flag.ContinueOnError), args, e)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef("использование: tags <repo>")
	}
	c, err := client(g, e)
	if err != nil {
		return err
	}
	tags, err := c.Tags(ctx, pos[0])
	if err != nil {
		return err
	}
	sort.Strings(tags)
	return printList(g, e, "tags", tags)
}

// output открывает файл для записи ("-" или пусто — stdout). Запись идёт во временный
// файл с последующим переименованием, чтобы не оставлять полуготовых архивов.
func output(path string, e env) (io.Writer, func(ok bool) error, error) {
	if path == "" || path == "-" {
		return e.stdout, func(bool) error { return nil }, nil
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), "."+filepath.Base(path)+".part-*")
	if err != nil {
		return nil, nil, err
	}
	bw := bufio.NewWriterSize(tmp, 1<<20)
	return bw, func(ok bool) error {
		if ok {
			if err := bw.Flush(); err != nil {
				ok = false
			}
		}
		cerr := tmp.Close()
		if !ok || cerr != nil {
			os.Remove(tmp.Name())
			return cerr
		}
		return os.Rename(tmp.Name(), path)
	}, nil
}

func platformFlag(fs *flag.FlagSet) *string {
	return fs.String("platform", "", "платформа os/arch[/variant] для multi-arch образов")
}

func parsePlatform(s string) (*registry.Platform, error) {
	if s == "" {
		return nil, nil
	}
	p, err := registry.ParsePlatform(s)
	if err != nil {
		return nil, usageError{err.Error()}
	}
	return p, nil
}

func cmdManifest(ctx context.Context, g globals, args []string, e env, wantConfig bool) error {
	fs := flag.NewFlagSet("manifest", flag.ContinueOnError)
	plat := platformFlag(fs)
	out := fs.String("o", "", "файл для записи (по умолчанию stdout)")
	pos, err := parse(fs, args, e)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef("использование: manifest|config <repo[:tag|@digest]> [--platform os/arch] [-o файл]")
	}
	ref, err := registry.ParseReference(pos[0], "latest")
	if err != nil {
		return usageError{err.Error()}
	}
	p, err := parsePlatform(*plat)
	if err != nil {
		return err
	}
	c, err := client(g, e)
	if err != nil {
		return err
	}
	var data []byte
	switch {
	case wantConfig:
		ri, err := c.ResolveImage(ctx, ref.Repository, ref.Ref(), p)
		if err != nil {
			return err
		}
		if data, err = c.GetBlobBytes(ctx, ref.Repository, ri.Image.Config.Digest, 32<<20); err != nil {
			return err
		}
	case p != nil:
		ri, err := c.ResolveImage(ctx, ref.Repository, ref.Ref(), p)
		if err != nil {
			return err
		}
		data = ri.Manifest.Raw
	default:
		m, err := c.GetManifest(ctx, ref.Repository, ref.Ref())
		if err != nil {
			return err
		}
		data = m.Raw
		fmt.Fprintf(e.stderr, "# %s %s\n", m.MediaType, m.Digest)
	}
	w, done, err := output(*out, e)
	if err != nil {
		return err
	}
	_, werr := w.Write(data)
	if werr == nil && (*out == "" || *out == "-") && len(data) > 0 && data[len(data)-1] != '\n' {
		_, werr = w.Write([]byte("\n"))
	}
	if err := done(werr == nil); err != nil {
		return err
	}
	return werr
}

func progressPrinter(e env, enabled bool) func(registry.ProgressEvent) {
	if !enabled {
		return nil
	}
	return func(ev registry.ProgressEvent) {
		switch ev.Stage {
		case "blob":
			fmt.Fprintf(e.stderr, "  blob     %s  %s\n", ev.Digest, humanSize(ev.Size))
		case "skip":
			fmt.Fprintf(e.stderr, "  exists   %s  %s\n", ev.Digest, humanSize(ev.Size))
		case "manifest":
			fmt.Fprintf(e.stderr, "  manifest %s\n", ev.Digest)
		}
	}
}

func humanSize(n int64) string {
	const unit = 1024
	if n < unit {
		return fmt.Sprintf("%d B", n)
	}
	div, exp := int64(unit), 0
	for m := n / unit; m >= unit; m /= unit {
		div *= unit
		exp++
	}
	return fmt.Sprintf("%.1f %ciB", float64(n)/float64(div), "KMGTPE"[exp])
}

func cmdExport(ctx context.Context, g globals, args []string, e env) error {
	fs := flag.NewFlagSet("export", flag.ContinueOnError)
	plat := platformFlag(fs)
	out := fs.String("o", "", "файл архива (обязательно; '-' — stdout)")
	quiet := fs.Bool("q", false, "не выводить прогресс")
	pos, err := parse(fs, args, e)
	if err != nil {
		return err
	}
	if len(pos) != 1 || *out == "" {
		return usagef("использование: export <repo[:tag|@digest]> -o файл.tar [--platform os/arch]")
	}
	ref, err := registry.ParseReference(pos[0], "latest")
	if err != nil {
		return usageError{err.Error()}
	}
	p, err := parsePlatform(*plat)
	if err != nil {
		return err
	}
	c, err := client(g, e)
	if err != nil {
		return err
	}
	w, done, err := output(*out, e)
	if err != nil {
		return err
	}
	opts := registry.ExportOptions{Platform: p, Progress: progressPrinter(e, !*quiet && *out != "-")}
	if ref.Tag != "" {
		opts.RepoTag = c.PullHost() + "/" + ref.Repository + ":" + ref.Tag
	}
	res, err := c.ExportImage(ctx, ref.Repository, ref.Ref(), w, opts)
	if derr := done(err == nil); err == nil {
		err = derr
	}
	if err != nil {
		return err
	}
	if *out != "-" {
		fmt.Fprintf(e.stderr, "exported %s (%s, %d layers, %s) → %s\n", res.Digest, orDefault(res.Platform, "single-platform"), res.Layers, humanSize(res.Bytes), *out)
	}
	return nil
}

func orDefault(s, d string) string {
	if s == "" {
		return d
	}
	return s
}

func cmdLayer(ctx context.Context, g globals, args []string, e env) error {
	fs := flag.NewFlagSet("layer", flag.ContinueOnError)
	out := fs.String("o", "", "файл (обязательно; '-' — stdout)")
	pos, err := parse(fs, args, e)
	if err != nil {
		return err
	}
	if len(pos) != 1 || *out == "" {
		return usagef("использование: layer <repo@sha256:...> -o файл")
	}
	ref, err := registry.ParseReference(pos[0], "")
	if err != nil || ref.Digest == "" {
		return usagef("ожидается ссылка вида repo@sha256:<digest>")
	}
	c, err := client(g, e)
	if err != nil {
		return err
	}
	rc, _, err := c.GetBlob(ctx, ref.Repository, ref.Digest)
	if err != nil {
		return err
	}
	defer rc.Close()
	w, done, err := output(*out, e)
	if err != nil {
		return err
	}
	n, err := io.Copy(w, rc)
	if derr := done(err == nil); err == nil {
		err = derr
	}
	if err != nil {
		return err
	}
	if *out != "-" {
		fmt.Fprintf(e.stderr, "saved %s (%s) → %s\n", ref.Digest, humanSize(n), *out)
	}
	return nil
}

func cmdImport(ctx context.Context, g globals, args []string, e env) error {
	fs := flag.NewFlagSet("import", flag.ContinueOnError)
	plat := platformFlag(fs)
	source := fs.String("source", "", "образ в архиве, если их несколько (тег или имя)")
	quiet := fs.Bool("q", false, "не выводить прогресс")
	pos, err := parse(fs, args, e)
	if err != nil {
		return err
	}
	if len(pos) != 2 {
		return usagef("использование: import <файл.tar> <repo:tag> [--platform os/arch] [--source ref]")
	}
	ref, err := registry.ParseReference(pos[1], "")
	if err != nil || ref.Tag == "" || ref.Digest != "" {
		return usagef("целевая ссылка должна иметь вид repo:tag")
	}
	p, err := parsePlatform(*plat)
	if err != nil {
		return err
	}
	c, err := client(g, e)
	if err != nil {
		return err
	}
	res, err := c.ImportImage(ctx, pos[0], registry.ImportOptions{
		Repository: ref.Repository, Tag: ref.Tag, Platform: p, SourceRef: *source,
		Progress: progressPrinter(e, !*quiet),
	})
	if err != nil {
		return err
	}
	if g.json {
		return writeJSON(e.stdout, res)
	}
	fmt.Fprintf(e.stdout, "imported %s@%s (format %s, pushed %d blobs / %s, existing %d)\n",
		res.Reference, res.Digest, res.Format, res.BlobsPushed, humanSize(res.BytesPushed), res.BlobsSkipped)
	return nil
}

// cmdCopy копирует образ из реестра-источника (-r/--url) в реестр-приёмник (--to)
// на стороне панели, без промежуточного архива. digest сохраняется бит-в-бит.
func cmdCopy(ctx context.Context, g globals, args []string, e env) error {
	fs := flag.NewFlagSet("copy", flag.ContinueOnError)
	plat := platformFlag(fs)
	to := fs.String("to", "", "реестр-приёмник из конфигурации (обязательно)")
	quiet := fs.Bool("q", false, "не выводить прогресс")
	pos, err := parse(fs, args, e)
	if err != nil {
		return err
	}
	if len(pos) != 2 || *to == "" {
		return usagef("использование: copy <src-repo:tag|@digest> <dst-repo:tag> --to <реестр> [--platform os/arch]")
	}
	sref, err := registry.ParseReference(pos[0], "")
	if err != nil {
		return usageError{err.Error()}
	}
	if sref.Tag == "" && sref.Digest == "" {
		return usagef("источник должен иметь вид repo:tag или repo@digest")
	}
	dref, err := registry.ParseReference(pos[1], "")
	if err != nil || dref.Tag == "" || dref.Digest != "" {
		return usagef("приёмник должен иметь вид repo:tag")
	}
	p, err := parsePlatform(*plat)
	if err != nil {
		return err
	}
	l, _, err := loadConfig(g, e)
	if err != nil {
		return err
	}
	srcName := g.registry
	if g.url != "" && srcName == "" {
		srcName = "cli"
	}
	srcCfg, ok := l.Config.Registry(srcName)
	if !ok {
		if srcName == "" {
			return usagef("в конфигурации нет реестров")
		}
		return usagef("реестр %q не найден в конфигурации", srcName)
	}
	if _, ok := l.Config.Registry(*to); !ok {
		return usagef("реестр-приёмник %q не найден в конфигурации", *to)
	}
	regs, _, err := server.BuildRegistries(l.Config, "regpanel-cli/"+version.Version)
	if err != nil {
		return err
	}
	src, ok := regs[srcCfg.Name]
	if !ok {
		return usagef("реестр-источник %q не найден", srcCfg.Name)
	}
	dst := regs[*to]
	if dst == nil {
		return usagef("реестр-приёмник %q не найден", *to)
	}
	res, err := registry.CopyImage(ctx, src, sref.Repository, sref.Ref(), dst, registry.CopyOptions{
		TargetRepo: dref.Repository, TargetTag: dref.Tag, Platform: p,
		Progress: progressPrinter(e, !*quiet),
	})
	if err != nil {
		return err
	}
	if g.json {
		return writeJSON(e.stdout, res)
	}
	fmt.Fprintf(e.stdout, "copied %s → %s (digest %s, pushed %d blobs / %s, existing %d)\n",
		res.Source, res.Target, res.Digest, res.BlobsPushed, humanSize(res.BytesPushed), res.BlobsSkipped)
	return nil
}

// cmdPull импортирует образ из произвольного внешнего реестра (Docker Hub,
// ghcr.io, quay.io, приватный реестр) в реестр-приёмник (--to). Источник задаётся
// ссылкой (nginx:1.25, ghcr.io/owner/app:1, https://host/repo:tag); креды
// задаются разово через флаги и не сохраняются. CLI запускается оператором на
// своей машине, поэтому SSRF-щит панели не применяется.
func cmdPull(ctx context.Context, g globals, args []string, e env) error {
	fs := flag.NewFlagSet("pull", flag.ContinueOnError)
	plat := platformFlag(fs)
	to := fs.String("to", "", "реестр-приёмник из конфигурации (обязательно)")
	quiet := fs.Bool("q", false, "не выводить прогресс")
	srcUser := fs.String("source-username", "", "учётная запись внешнего реестра (разово)")
	srcPass := fs.String("source-password", "", "пароль внешнего реестра (разово; flag или env REGPANEL_SOURCE_PASSWORD)")
	srcToken := fs.String("source-token", "", "статический bearer-токен внешнего реестра (разово)")
	srcInsecure := fs.Bool("insecure-source", false, "не проверять TLS-сертификат внешнего реестра")
	srcCA := fs.String("source-ca", "", "файл CA для внешнего реестра")
	pos, err := parse(fs, args, e)
	if err != nil {
		return err
	}
	if len(pos) != 2 || *to == "" {
		return usagef("использование: pull <src-ref|url> <dst-repo:tag> --to <реестр> [--platform os/arch] [--source-username U --source-password P] [--source-token T] [--insecure-source] [--source-ca файл]")
	}
	if *srcPass == "" {
		*srcPass = e.getenv("REGPANEL_SOURCE_PASSWORD")
	}
	src, err := registry.ParseImageSource(pos[0])
	if err != nil {
		return usageError{err.Error()}
	}
	dref, err := registry.ParseReference(pos[1], "")
	if err != nil || dref.Tag == "" || dref.Digest != "" {
		return usagef("приёмник должен иметь вид repo:tag")
	}
	p, err := parsePlatform(*plat)
	if err != nil {
		return err
	}
	l, _, err := loadConfig(g, e)
	if err != nil {
		return err
	}
	if _, ok := l.Config.Registry(*to); !ok {
		return usagef("реестр-приёмник %q не найден в конфигурации", *to)
	}
	regs, _, err := server.BuildRegistries(l.Config, "regpanel-cli/"+version.Version)
	if err != nil {
		return err
	}
	dst := regs[*to]
	if dst == nil {
		return usagef("реестр-приёмник %q не найден в конфигурации", *to)
	}
	if dst.ReadOnly() {
		return errors.New("реестр-приёмник в конфигурации запрещён для записи (readOnly: true)")
	}
	srcClient, err := registry.New(registry.Options{
		URL: src.URL, Name: src.Name, PullHost: src.PullHost,
		Username: *srcUser, Password: *srcPass, Token: *srcToken,
		Insecure: *srcInsecure, CAFile: *srcCA,
	})
	if err != nil {
		return err
	}
	// Проверка подключения и кредов до начала переноса (внешний реестр не в конфиге).
	if err := srcClient.Ping(ctx); err != nil {
		return err
	}
	res, err := registry.CopyImage(ctx, srcClient, src.Repo, src.Ref, dst, registry.CopyOptions{
		TargetRepo: dref.Repository, TargetTag: dref.Tag, Platform: p,
		Progress: progressPrinter(e, !*quiet),
	})
	if err != nil {
		return err
	}
	if g.json {
		return writeJSON(e.stdout, res)
	}
	fmt.Fprintf(e.stdout, "imported %s → %s (digest %s, pushed %d blobs / %s, existing %d)\n",
		res.Source, res.Target, res.Digest, res.BlobsPushed, humanSize(res.BytesPushed), res.BlobsSkipped)
	return nil
}

// cmdDelete удаляет тег (резолвится в digest) или манифест по digest. Без -y
// запрашивает подтверждение: удаление необратимо для имени, а блобы освобождает
// только сборка мусора реестра.
func cmdDelete(ctx context.Context, g globals, args []string, e env) error {
	fs := flag.NewFlagSet("delete", flag.ContinueOnError)
	yes := fs.Bool("y", false, "не спрашивать подтверждение")
	fs.BoolVar(yes, "yes", false, "не спрашивать подтверждение")
	pos, err := parse(fs, args, e)
	if err != nil {
		return err
	}
	if len(pos) != 1 {
		return usagef("использование: delete <repo:tag|repo@digest> [-y]")
	}
	ref, err := registry.ParseReference(pos[0], "")
	if err != nil {
		return usageError{err.Error()}
	}
	c, err := client(g, e)
	if err != nil {
		return err
	}
	if !*yes {
		if err := confirmDelete(e, c.Name()+"/"+ref.String()); err != nil {
			return err
		}
	}
	result := map[string]any{"registry": c.Name(), "repository": ref.Repository, "reference": ref.Ref(), "deleted": true}
	if ref.Digest != "" {
		err = c.DeleteManifest(ctx, ref.Repository, ref.Digest)
		result["digest"] = ref.Digest
	} else {
		var dg string
		dg, err = c.DeleteTag(ctx, ref.Repository, ref.Tag)
		result["tag"] = ref.Tag
		result["digest"] = dg
	}
	if err != nil {
		return err
	}
	if g.json {
		return writeJSON(e.stdout, result)
	}
	fmt.Fprintf(e.stdout, "deleted %s/%s (digest %v)\n", c.Name(), ref.String(), result["digest"])
	fmt.Fprintln(e.stderr, "примечание: место на диске освободит сборка мусора реестра (registry garbage-collect, zot gc)")
	return nil
}

func confirmDelete(e env, target string) error {
	return confirmPrompt(e, fmt.Sprintf("Удалить %s? Это нельзя отменить", target))
}

// confirmPrompt запрашивает текстовое подтверждение (y/yes/да).
func confirmPrompt(e env, question string) error {
	fmt.Fprintf(e.stderr, "%s. Введите \"yes\" для подтверждения: ", question)
	line, err := bufio.NewReader(io.LimitReader(e.stdin, 4096)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes", "да":
		return nil
	}
	return usagef("операция отменена (для неинтерактивного запуска используйте -y)")
}

// cmdCleanup пакетно удаляет ссылки (теги/digest) репозитория через провайдерский
// Container API. Требуется настроенный containerAPI у реестра.
func cmdCleanup(ctx context.Context, g globals, args []string, e env) error {
	fs := flag.NewFlagSet("cleanup", flag.ContinueOnError)
	yes := fs.Bool("y", false, "не спрашивать подтверждение")
	fs.BoolVar(yes, "yes", false, "не спрашивать подтверждение")
	pos, err := parse(fs, args, e)
	if err != nil {
		return err
	}
	if len(pos) < 2 {
		return usagef("использование: cleanup <repo> <ref>… [-y]")
	}
	repo, refs := pos[0], pos[1:]
	if err := registry.ValidateRepository(repo); err != nil {
		return usageError{err.Error()}
	}
	for _, ref := range refs {
		if err := registry.ValidateReference(ref); err != nil {
			return usageError{fmt.Sprintf("reference %q: %v", ref, err)}
		}
	}
	c, err := client(g, e)
	if err != nil {
		return err
	}
	if !*yes {
		if err := confirmPrompt(e, fmt.Sprintf("Удалить %d ссылок из %s/%s? Это нельзя отменить", len(refs), c.Name(), repo)); err != nil {
			return err
		}
	}
	res, err := c.Cleanup(ctx, repo, refs)
	if err != nil {
		return err
	}
	if g.json {
		return writeJSON(e.stdout, map[string]any{
			"registry": c.Name(), "repository": repo,
			"deleted": res.Deleted, "failed": res.Failed,
		})
	}
	fmt.Fprintf(e.stdout, "cleanup %s/%s: удалено %d, ошибок %d\n", c.Name(), repo, len(res.Deleted), len(res.Failed))
	for _, f := range res.Failed {
		fmt.Fprintf(e.stderr, "  %s: %s\n", f.Reference, f.Error)
	}
	if len(res.Failed) > 0 {
		return errors.New("не все ссылки удалены")
	}
	return nil
}

// cmdGC запускает сборку мусора реестра через провайдерский Container API.
func cmdGC(ctx context.Context, g globals, args []string, e env) error {
	fs := flag.NewFlagSet("gc", flag.ContinueOnError)
	yes := fs.Bool("y", false, "не спрашивать подтверждение")
	fs.BoolVar(yes, "yes", false, "не спрашивать подтверждение")
	untagged := fs.Bool("untagged", false, "удалить также образы без тегов")
	if _, err := parse(fs, args, e); err != nil {
		return err
	}
	c, err := client(g, e)
	if err != nil {
		return err
	}
	if !*yes {
		if err := confirmPrompt(e, fmt.Sprintf("Запустить сборку мусора в %s?", c.Name())); err != nil {
			return err
		}
	}
	res, err := c.GarbageCollect(ctx, *untagged)
	if err != nil {
		return err
	}
	if g.json {
		return writeJSON(e.stdout, map[string]any{"registry": c.Name(), "started": res.Started, "deleteUntagged": *untagged})
	}
	fmt.Fprintf(e.stdout, "сборка мусора запущена в %s (delete-untagged=%t)\n", c.Name(), *untagged)
	fmt.Fprintln(e.stderr, "примечание: GC выполняется асинхронно; следите за статусом в панели или у провайдера")
	return nil
}

func cmdCheck(g globals, e env) error {
	l, _, err := loadConfig(g, e)
	if err != nil {
		return err
	}
	c := l.Config
	scheme := "http"
	if c.Server.TLS.Enabled {
		scheme = "https"
		if c.Server.TLS.UsesSelfSigned() {
			scheme += " (self-signed)"
		}
	}
	fmt.Fprintf(e.stdout, "configuration OK\n  sources:    %s\n  listen:     %s %s\n  basic auth: %v (%d users)\n  registries: %d\n  watch:      %v every %s\n",
		strings.Join(l.Sources, ", "), c.Server.Listen, scheme, c.Server.Auth.Basic.Enabled, len(c.Server.Auth.Basic.Users),
		len(c.Registries), c.Watch.IsEnabled(), c.Watch.Interval)
	for _, r := range c.Registries {
		fmt.Fprintf(e.stdout, "    - %s %s\n", r.Name, r.URL)
	}
	return nil
}

func cmdHash(args []string, e env) error {
	fs := flag.NewFlagSet("hash-password", flag.ContinueOnError)
	iter := fs.Int("iterations", config.DefaultIterations, "число итераций PBKDF2")
	if _, err := parse(fs, args, e); err != nil {
		return err
	}
	if f, ok := e.stdin.(*os.File); ok {
		if st, err := f.Stat(); err == nil && st.Mode()&os.ModeCharDevice != 0 {
			fmt.Fprint(e.stderr, "Пароль (ввод отображается; для скрытого ввода: read -rs P && echo \"$P\" | regpanel hash-password): ")
		}
	}
	line, err := bufio.NewReader(io.LimitReader(e.stdin, 4096)).ReadString('\n')
	if err != nil && !errors.Is(err, io.EOF) {
		return err
	}
	pw := strings.TrimRight(line, "\r\n")
	if pw == "" {
		return usagef("пустой пароль")
	}
	h, err := config.HashPassword(pw, *iter)
	if err != nil {
		return err
	}
	fmt.Fprintln(e.stdout, h)
	return nil
}

// cmdHealthcheck обращается к /healthz локального сервиса. Адрес берётся из
// server.listen (0.0.0.0 → 127.0.0.1); для самоподписанного TLS на loopback
// проверка сертификата отключается — это проверка живости, а не доверия.
func cmdHealthcheck(ctx context.Context, g globals, args []string, e env) error {
	fs := flag.NewFlagSet("healthcheck", flag.ContinueOnError)
	u := fs.String("url", e.getenv("REGPANEL_HEALTHCHECK_URL"), "полный URL /healthz")
	if _, err := parse(fs, args, e); err != nil {
		return err
	}
	target := *u
	if target == "" {
		listen, scheme := config.DefaultListen, "http"
		l, _, err := loadConfig(g, e)
		var ue usageError
		switch {
		case err == nil:
			listen = l.Config.Server.Listen
			if l.Config.Server.TLS.Enabled {
				scheme = "https"
			}
		case errors.As(err, &ue) && len(g.configs) == 0:
			// конфигурации нет — проверяем адрес по умолчанию
		default:
			return fmt.Errorf("cannot determine listen address: %w", err)
		}
		host, port, err := net.SplitHostPort(listen)
		if err != nil {
			return err
		}
		if host == "" || host == "0.0.0.0" || host == "::" {
			host = "127.0.0.1"
		}
		target = scheme + "://" + net.JoinHostPort(host, port) + "/healthz"
	}
	pu, err := url.Parse(target)
	if err != nil {
		return usageError{err.Error()}
	}
	tr := http.DefaultTransport.(*http.Transport).Clone()
	tr.Proxy = nil
	if ip := net.ParseIP(pu.Hostname()); (ip != nil && ip.IsLoopback()) || pu.Hostname() == "localhost" {
		tr.TLSClientConfig = &tls.Config{InsecureSkipVerify: true} //nolint:gosec // проверка живости loopback
	}
	hc := &http.Client{Transport: tr, Timeout: 5 * time.Second}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, target, nil)
	if err != nil {
		return err
	}
	resp, err := hc.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return fmt.Errorf("%s: %s", target, resp.Status)
	}
	fmt.Fprintln(e.stdout, "ok")
	return nil
}
