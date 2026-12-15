package mcp

import (
	"fmt"
	"log/slog"
	"os"
	"strings"
	"unicode"

	"github.com/alekseybb197/regpanel/internal/config"
	"github.com/alekseybb197/regpanel/internal/registry"
)

// Snapshot — согласованный снимок рабочей конфигурации и клиентов реестров.
// HTTP-транспорт отдаёт новый снимок на каждый запрос (горячая перезагрузка),
// stdio — подменяет его атомарно при перечитывании конфигурации.
type Snapshot struct {
	Config     *config.Config
	Registries map[string]*registry.Client
	Order      []string
}

// Provider возвращает актуальный снимок. Не должен возвращать nil.
type Provider func() Snapshot

// App — прикладной слой MCP: выбор реестра, ограничения доступа и аудит.
// Инструменты работают напрямую с registry.Client, без CLI-подпроцессов и
// self-HTTP-запросов.
type App struct {
	Version  string
	Logger   *slog.Logger
	Provider Provider
}

// snapshot — текущий снимок; nil только при ошибке конфигурации.
func (a *App) snapshot() Snapshot {
	if a.Provider == nil {
		return Snapshot{}
	}
	return a.Provider()
}

func (a *App) log() *slog.Logger {
	if a.Logger == nil {
		return slog.Default()
	}
	return a.Logger
}

// accessible — имена реестров, разрешённых для MCP (в порядке конфигурации).
func (a *App) accessible(st Snapshot) []string {
	allow := map[string]bool{}
	if st.Config != nil {
		for _, n := range st.Config.MCP.Registries {
			allow[n] = true
		}
	}
	out := make([]string, 0, len(st.Order))
	for _, n := range st.Order {
		if st.Registries[n] == nil {
			continue
		}
		if len(allow) > 0 && !allow[n] {
			continue
		}
		out = append(out, n)
	}
	return out
}

// pick выбирает реестр по имени. Пустое имя допустимо, только если доступен
// ровно один реестр — неоднозначный выбор не угадываем.
func (a *App) pick(st Snapshot, name string) (*registry.Client, string, error) {
	names := a.accessible(st)
	if len(names) == 0 {
		return nil, "", fmt.Errorf("no registries are available to MCP (check mcp.registries)")
	}
	if name == "" {
		if len(names) == 1 {
			return st.Registries[names[0]], names[0], nil
		}
		return nil, "", fmt.Errorf("registry is required; available: %s", strings.Join(names, ", "))
	}
	for _, n := range names {
		if n == name {
			return st.Registries[n], n, nil
		}
	}
	return nil, "", fmt.Errorf("registry %q is not available to MCP; available: %s", name, strings.Join(names, ", "))
}

// writeAllowed проверяет глобальный readOnly MCP и readOnly конкретного реестра.
func (a *App) writeAllowed(st Snapshot, c *registry.Client) error {
	if st.Config != nil && st.Config.MCP.IsReadOnly() {
		return fmt.Errorf("MCP is read-only (mcp.readOnly: true); mutating tools are disabled")
	}
	if c.ReadOnly() {
		return fmt.Errorf("registry %q is read-only (readOnly: true)", c.Name())
	}
	return nil
}

func (a *App) externalImport(st Snapshot) config.ExternalRegistries {
	if st.Config == nil {
		return config.ExternalRegistries{}
	}
	return st.Config.Server.ExternalRegistries
}

// audit фиксирует мутирующую операцию. Значения — только проверенные
// идентификаторы и digest, без секретов.
func (a *App) audit(tool, registryName, repository, reference string) {
	a.log().Info("mcp mutation",
		"tool", tool, "registry", registryName, "repository", repository, "reference", reference)
}

func (a *App) visibleToolNames(st Snapshot) []string {
	allow := map[string]bool{}
	ro := true
	files := false
	if st.Config != nil {
		for _, n := range st.Config.MCP.Tools {
			allow[n] = true
		}
		ro = st.Config.MCP.IsReadOnly()
		files = st.Config.MCP.FilesDir != ""
	}
	names := make([]string, 0, len(allTools))
	for _, t := range allTools {
		if ro && !t.readOnly {
			continue
		}
		// Файловые инструменты без mcp.filesDir недоступны — не показываем их.
		if t.fileTool && !files {
			continue
		}
		if len(allow) > 0 && !allow[t.name] {
			continue
		}
		names = append(names, t.name)
	}
	return names
}

// filesRoot открывает каталог-песочницу mcp.filesDir. os.Root не позволяет
// выйти за каталог: имена с «..» и симлинки наружу отвергаются на уровне ОС.
// Без mcp.filesDir (или при ошибке открытия) инструменты не работают.
func (a *App) filesRoot(st Snapshot) (*os.Root, error) {
	dir := ""
	if st.Config != nil {
		dir = st.Config.MCP.FilesDir
	}
	if dir == "" {
		return nil, fmt.Errorf("file tools require mcp.filesDir to be set")
	}
	root, err := os.OpenRoot(dir)
	if err != nil {
		return nil, fmt.Errorf("open mcp.filesDir: %w", err)
	}
	return root, nil
}

// sanitize очищает строку из реестра для вывода агенту: убирает управляющие
// символы и bidi-переопределения, схлопывает переводы строк и ограничивает
// длину. Данные реестра не должны выглядеть как инструкции агенту.
func sanitize(s string, max int) string {
	if s == "" {
		return ""
	}
	if max <= 0 {
		max = 256
	}
	var b strings.Builder
	b.Grow(min(len(s), max))
	n := 0
	truncated := false
	for _, r := range s {
		if r == '\n' || r == '\r' || r == '\t' {
			r = ' '
		}
		if unicode.IsControl(r) || isBidiControl(r) {
			continue
		}
		if n >= max {
			truncated = true
			break
		}
		b.WriteRune(r)
		n++
	}
	if truncated {
		b.WriteString("…")
	}
	return b.String()
}

// isBidiControl — символы направления текста, которыми подделывают порядок вывода.
func isBidiControl(r rune) bool {
	switch r {
	case '‪', '‫', '‬', '‭', '‮',
		'⁦', '⁧', '⁨', '⁩', '‎', '‏':
		return true
	}
	return false
}

// sanitizeList очищает список строк и ограничивает его длину.
func sanitizeList(in []string, maxItems, maxLen int) ([]string, bool) {
	if maxItems <= 0 {
		maxItems = 5000
	}
	out := make([]string, 0, min(len(in), maxItems))
	for i, s := range in {
		if i >= maxItems {
			return out, true
		}
		out = append(out, sanitize(s, maxLen))
	}
	return out, false
}

// sanitizeListOnly — sanitizeList без признака усечения (для вложенных полей).
func sanitizeListOnly(in []string, maxItems, maxLen int) []string {
	out, _ := sanitizeList(in, maxItems, maxLen)
	return out
}

// sanitizeMap очищает ключи и значения словаря.
func sanitizeMap(in map[string]string, maxItems int) map[string]string {
	if in == nil {
		return nil
	}
	out := make(map[string]string, len(in))
	n := 0
	for k, v := range in {
		if maxItems > 0 && n >= maxItems {
			break
		}
		out[sanitize(k, 128)] = sanitize(v, 1024)
		n++
	}
	return out
}
