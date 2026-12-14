package mcp

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/alekseybb197/regpanel/internal/registry"
)

// tool — описание инструмента MCP.
type tool struct {
	name        string
	title       string
	description string
	readOnly    bool
	schema      schemaObj
	call        func(ctx context.Context, a *App, args json.RawMessage) (*toolResult, error)
}

// toolResult — результат вызова инструмента.
type toolResult struct {
	// Structured — данные для structuredContent (машиночитаемый ответ).
	Structured any
	// Text — короткое текстовое резюме по фиксированному шаблону (без данных реестра).
	Text string
	// IsError — ошибка инструмента (не протокола).
	IsError bool
}

// allTools — каталог инструментов в порядке вывода. Изменение порядка —
// изменение tools/list, поэтому оно стабильно.
var allTools = []tool{
	{
		name:        "list_registries",
		title:       "List registries",
		description: "Список реестров regpanel, доступных MCP: имя, адрес, признак read-only и провайдерский Container API.",
		readOnly:    true,
		schema:      objectSchema(schemaObj{}),
		call:        callListRegistries,
	},
	{
		name:        "list_repositories",
		title:       "List repositories",
		description: "Каталог репозиториев реестра. registry можно опустить, если MCP доступен ровно один реестр.",
		readOnly:    true,
		schema: objectSchema(schemaObj{
			"registry": strProp("имя реестра из конфигурации"),
		}),
		call: callListRepositories,
	},
	{
		name:        "list_tags",
		title:       "List tags",
		description: "Теги репозитория (через провайдерский Container API, если он настроен).",
		readOnly:    true,
		schema: objectSchema(schemaObj{
			"registry":   strProp("имя реестра из конфигурации"),
			"repository": strProp("имя репозитория"),
		}, "repository"),
		call: callListTags,
	},
	{
		name:        "inspect_image",
		title:       "Inspect image",
		description: "Метаданные образа: digest, медиатип, платформа, entrypoint/cmd, env, labels, порты и история слоёв.",
		readOnly:    true,
		schema: objectSchema(schemaObj{
			"registry":   strProp("имя реестра из конфигурации"),
			"repository": strProp("имя репозитория"),
			"reference":  strProp("тег или digest"),
			"platform":   strProp("платформа os/arch[/variant] для multi-arch индекса"),
		}, "repository", "reference"),
		call: callInspectImage,
	},
	{
		name:        "get_manifest",
		title:       "Get manifest",
		description: "Манифест образа: медиатип, digest и, по запросу, сырой JSON (усечён до 256 KiB).",
		readOnly:    true,
		schema: objectSchema(schemaObj{
			"registry":   strProp("имя реестра из конфигурации"),
			"repository": strProp("имя репозитория"),
			"reference":  strProp("тег или digest"),
			"raw":        boolProp("вернуть сырой JSON манифеста"),
		}, "repository", "reference"),
		call: callGetManifest,
	},
	{
		name:        "copy_image",
		title:       "Copy image",
		description: "Копирование образа между реестрами regpanel. Требует confirm_digest — digest источника, полученный из предыдущего вызова.",
		readOnly:    false,
		schema: objectSchema(schemaObj{
			"sourceRegistry":   strProp("реестр-источник"),
			"sourceRepository": strProp("репозиторий источника"),
			"reference":        strProp("тег или digest источника"),
			"targetRegistry":   strProp("реестр-приёмник"),
			"targetRepository": strProp("репозиторий в приёмнике (по умолчанию как у источника)"),
			"targetTag":        strProp("тег в приёмнике (по умолчанию как у источника)"),
			"platform":         strProp("скопировать одну платформу os/arch[/variant] вместо всего индекса"),
			"confirm_digest":   strProp("подтверждение: digest источника"),
		}, "sourceRegistry", "sourceRepository", "reference", "targetRegistry", "confirm_digest"),
		call: callCopyImage,
	},
	{
		name:        "pull_external",
		title:       "Pull external image",
		description: "Импорт анонимного образа из внешнего реестра (Docker Hub, ghcr.io и т.п.) в реестр regpanel. Приватные источники через MCP не поддерживаются. Требует confirm_source — digest источника.",
		readOnly:    false,
		schema: objectSchema(schemaObj{
			"source":         strProp("внешняя ссылка: nginx:1.25, ghcr.io/owner/app:1, https://host/repo:tag"),
			"registry":       strProp("реестр-приёмник из конфигурации"),
			"repository":     strProp("репозиторий в приёмнике"),
			"tag":            strProp("тег в приёмнике"),
			"platform":       strProp("платформа os/arch[/variant]"),
			"confirm_source": strProp("подтверждение: digest источника"),
		}, "source", "registry", "repository", "tag", "confirm_source"),
		call: callPullExternal,
	},
	{
		name:        "delete_tag",
		title:       "Delete tag",
		description: "Удаление тега (манифест остаётся, пока на него ссылаются). Требует confirm_digest — digest, в который сейчас указывает тег.",
		readOnly:    false,
		schema: objectSchema(schemaObj{
			"registry":       strProp("имя реестра из конфигурации"),
			"repository":     strProp("имя репозитория"),
			"tag":            strProp("тег"),
			"confirm_digest": strProp("подтверждение: digest тега"),
		}, "repository", "tag", "confirm_digest"),
		call: callDeleteTag,
	},
	{
		name:        "delete_manifest",
		title:       "Delete manifest",
		description: "Удаление манифеста по digest. Требует confirm_digest — тот же digest.",
		readOnly:    false,
		schema: objectSchema(schemaObj{
			"registry":       strProp("имя реестра из конфигурации"),
			"repository":     strProp("имя репозитория"),
			"digest":         strProp("digest манифеста"),
			"confirm_digest": strProp("подтверждение: тот же digest"),
		}, "repository", "digest", "confirm_digest"),
		call: callDeleteManifest,
	},
}

// --- вспомогательное ---------------------------------------------------------

// argsError превращает ошибку разбора аргументов в результат-ошибку.
func argsError(err error) (*toolResult, error) {
	return &toolResult{Structured: map[string]any{"error": err.Error()}, Text: err.Error(), IsError: true}, nil
}

// confirmationRequired — двухэтапное подтверждение опасной операции: первый
// вызов без confirm ничего не меняет и возвращает digest для повтора.
func confirmationRequired(kind, digest, summary string) *toolResult {
	return &toolResult{
		Structured: map[string]any{
			"confirmationRequired": true,
			"kind":                 kind,
			"digest":               digest,
			"summary":              summary,
		},
		Text:    "Требуется подтверждение: " + summary + ". Повторите вызов с confirm_digest=" + digest + ".",
		IsError: true,
	}
}

func confirmMismatch(want, got string) *toolResult {
	return &toolResult{
		Structured: map[string]any{"confirmationRequired": true, "expected": want, "given": got},
		Text:       "Подтверждение не совпадает с текущим digest. Повторите с confirm_digest=" + want + ".",
		IsError:    true,
	}
}

func platformArg(s string) (*registry.Platform, error) {
	if s == "" {
		return nil, nil
	}
	return registry.ParsePlatform(s)
}

// --- инструменты ---------------------------------------------------------------

type listRegistriesArgs struct{}

func callListRegistries(_ context.Context, a *App, args json.RawMessage) (*toolResult, error) {
	var in listRegistriesArgs
	if e := DecodeParams(args, &in); e != nil {
		return argsError(fmt.Errorf("%s", e.Message))
	}
	st := a.snapshot()
	items := make([]map[string]any, 0, len(st.Order))
	for _, n := range a.accessible(st) {
		c := st.Registries[n]
		items = append(items, map[string]any{
			"name": n, "url": sanitize(c.URL(), 512), "readOnly": c.ReadOnly(), "containerApi": c.HasContainerAPI(),
		})
	}
	return &toolResult{Structured: map[string]any{"registries": items}, Text: fmt.Sprintf("Доступно реестров: %d.", len(items))}, nil
}

type registryRepoArgs struct {
	Registry   string `json:"registry"`
	Repository string `json:"repository"`
}

func callListRepositories(ctx context.Context, a *App, args json.RawMessage) (*toolResult, error) {
	var in struct {
		Registry string `json:"registry"`
	}
	if e := DecodeParams(args, &in); e != nil {
		return argsError(fmt.Errorf("%s", e.Message))
	}
	st := a.snapshot()
	c, name, err := a.pick(st, in.Registry)
	if err != nil {
		return argsError(err)
	}
	repos, err := c.Catalog(ctx)
	if err != nil {
		return argsError(fmt.Errorf("catalog: %w", err))
	}
	list, truncated := sanitizeList(repos, 5000, 512)
	res := map[string]any{"registry": name, "repositories": list}
	if truncated {
		res["truncated"] = true
	}
	return &toolResult{Structured: res, Text: fmt.Sprintf("Репозиториев в %s: %d.", name, len(list))}, nil
}

func callListTags(ctx context.Context, a *App, args json.RawMessage) (*toolResult, error) {
	var in registryRepoArgs
	if e := DecodeParams(args, &in); e != nil {
		return argsError(fmt.Errorf("%s", e.Message))
	}
	if err := registry.ValidateRepository(in.Repository); err != nil {
		return argsError(err)
	}
	st := a.snapshot()
	c, name, err := a.pick(st, in.Registry)
	if err != nil {
		return argsError(err)
	}
	tags, err := c.Tags(ctx, in.Repository)
	if err != nil {
		return argsError(fmt.Errorf("tags: %w", err))
	}
	list, truncated := sanitizeList(tags, 5000, 256)
	res := map[string]any{"registry": name, "repository": in.Repository, "tags": list}
	if truncated {
		res["truncated"] = true
	}
	return &toolResult{Structured: res, Text: fmt.Sprintf("Тегов в %s/%s: %d.", name, in.Repository, len(list))}, nil
}

type inspectArgs struct {
	Registry   string `json:"registry"`
	Repository string `json:"repository"`
	Reference  string `json:"reference"`
	Platform   string `json:"platform"`
}

func callInspectImage(ctx context.Context, a *App, args json.RawMessage) (*toolResult, error) {
	var in inspectArgs
	if e := DecodeParams(args, &in); e != nil {
		return argsError(fmt.Errorf("%s", e.Message))
	}
	if err := registry.ValidateRepository(in.Repository); err != nil {
		return argsError(err)
	}
	if err := registry.ValidateReference(in.Reference); err != nil {
		return argsError(err)
	}
	plat, err := platformArg(in.Platform)
	if err != nil {
		return argsError(err)
	}
	st := a.snapshot()
	c, name, err := a.pick(st, in.Registry)
	if err != nil {
		return argsError(err)
	}
	ri, err := c.ResolveImage(ctx, in.Repository, in.Reference, plat)
	if err != nil {
		return argsError(fmt.Errorf("resolve image: %w", err))
	}
	raw, err := c.GetBlobBytes(ctx, in.Repository, ri.Image.Config.Digest, 1<<20)
	if err != nil {
		return argsError(fmt.Errorf("image config: %w", err))
	}
	var cfg registry.ImageConfig
	if err := json.Unmarshal(raw, &cfg); err != nil {
		return argsError(fmt.Errorf("decode image config: %w", err))
	}
	history := make([]map[string]any, 0, len(cfg.History))
	for i, h := range cfg.History {
		if i >= 100 {
			break
		}
		history = append(history, map[string]any{
			"created":   sanitize(h.Created, 64),
			"createdBy": sanitize(h.CreatedBy, 512),
			"empty":     h.EmptyLayer,
		})
	}
	ports := make([]string, 0, len(cfg.Config.ExposedPorts))
	for p := range cfg.Config.ExposedPorts {
		ports = append(ports, sanitize(p, 64))
	}
	res := map[string]any{
		"registry":   name,
		"repository": in.Repository,
		"reference":  in.Reference,
		"digest":     ri.Manifest.Digest,
		"mediaType":  ri.Manifest.MediaType,
		"platform":   ri.Platform,
		"config": map[string]any{
			"architecture": sanitize(cfg.Architecture, 64),
			"os":           sanitize(cfg.OS, 64),
			"variant":      sanitize(cfg.Variant, 64),
			"created":      sanitize(cfg.Created, 64),
			"author":       sanitize(cfg.Author, 256),
			"user":         sanitize(cfg.Config.User, 128),
			"workingDir":   sanitize(cfg.Config.WorkingDir, 512),
			"entrypoint":   sanitizeListOnly(cfg.Config.Entrypoint, 64, 512),
			"cmd":          sanitizeListOnly(cfg.Config.Cmd, 64, 512),
			"env":          sanitizeListOnly(cfg.Config.Env, 256, 1024),
			"labels":       sanitizeMap(cfg.Config.Labels, 256),
			"exposedPorts": ports,
			"layers":       len(ri.Image.Layers),
		},
		"history": history,
	}
	return &toolResult{
		Structured: res,
		Text: fmt.Sprintf("Образ %s (%s), digest %s, платформа %s, слоёв %d.",
			in.Repository, in.Reference, ri.Manifest.Digest, orDash(ri.Platform), len(ri.Image.Layers)),
	}, nil
}

type manifestArgs struct {
	Registry   string `json:"registry"`
	Repository string `json:"repository"`
	Reference  string `json:"reference"`
	Raw        bool   `json:"raw"`
}

func callGetManifest(ctx context.Context, a *App, args json.RawMessage) (*toolResult, error) {
	var in manifestArgs
	if e := DecodeParams(args, &in); e != nil {
		return argsError(fmt.Errorf("%s", e.Message))
	}
	if err := registry.ValidateRepository(in.Repository); err != nil {
		return argsError(err)
	}
	if err := registry.ValidateReference(in.Reference); err != nil {
		return argsError(err)
	}
	st := a.snapshot()
	c, name, err := a.pick(st, in.Registry)
	if err != nil {
		return argsError(err)
	}
	m, err := c.GetManifest(ctx, in.Repository, in.Reference)
	if err != nil {
		return argsError(fmt.Errorf("manifest: %w", err))
	}
	res := map[string]any{
		"registry":   name,
		"repository": in.Repository,
		"reference":  in.Reference,
		"mediaType":  m.MediaType,
		"digest":     m.Digest,
		"size":       len(m.Raw),
	}
	if in.Raw {
		const limit = 256 << 10
		raw := m.Raw
		if len(raw) > limit {
			raw = raw[:limit]
			res["truncated"] = true
		}
		res["raw"] = string(raw)
	}
	return &toolResult{
		Structured: res,
		Text:       fmt.Sprintf("Манифест %s (%s), digest %s, %d байт.", in.Repository, in.Reference, m.Digest, len(m.Raw)),
	}, nil
}

type copyArgs struct {
	SourceRegistry   string `json:"sourceRegistry"`
	SourceRepository string `json:"sourceRepository"`
	Reference        string `json:"reference"`
	TargetRegistry   string `json:"targetRegistry"`
	TargetRepository string `json:"targetRepository"`
	TargetTag        string `json:"targetTag"`
	Platform         string `json:"platform"`
	ConfirmDigest    string `json:"confirm_digest"`
}

func callCopyImage(ctx context.Context, a *App, args json.RawMessage) (*toolResult, error) {
	var in copyArgs
	if e := DecodeParams(args, &in); e != nil {
		return argsError(fmt.Errorf("%s", e.Message))
	}
	if err := registry.ValidateRepository(in.SourceRepository); err != nil {
		return argsError(err)
	}
	if err := registry.ValidateReference(in.Reference); err != nil {
		return argsError(err)
	}
	if in.TargetRepository == "" {
		in.TargetRepository = in.SourceRepository
	}
	if err := registry.ValidateRepository(in.TargetRepository); err != nil {
		return argsError(err)
	}
	// Тег источника переносится в приёмник; при копировании по digest
	// целевой тег задаёт вызывающий.
	if in.TargetTag == "" && registry.ValidateDigest(in.Reference) != nil {
		in.TargetTag = in.Reference
	}
	if in.TargetTag == "" {
		return argsError(fmt.Errorf("targetTag is required when copying by digest"))
	}
	if err := registry.ValidateTag(in.TargetTag); err != nil {
		return argsError(err)
	}
	plat, err := platformArg(in.Platform)
	if err != nil {
		return argsError(err)
	}
	st := a.snapshot()
	src, srcName, err := a.pick(st, in.SourceRegistry)
	if err != nil {
		return argsError(err)
	}
	dst, dstName, err := a.pick(st, in.TargetRegistry)
	if err != nil {
		return argsError(err)
	}
	if err := a.writeAllowed(st, dst); err != nil {
		return argsError(err)
	}
	d, err := src.HeadManifest(ctx, in.SourceRepository, in.Reference)
	if err != nil {
		return argsError(fmt.Errorf("resolve source: %w", err))
	}
	if in.ConfirmDigest == "" {
		return confirmationRequired("copy", d.Digest,
			fmt.Sprintf("копирование %s/%s:%s в %s/%s:%s", srcName, in.SourceRepository, in.Reference, dstName, in.TargetRepository, in.TargetTag)), nil
	}
	if in.ConfirmDigest != d.Digest {
		return confirmMismatch(d.Digest, in.ConfirmDigest), nil
	}
	var tempDir string
	if st.Config != nil {
		tempDir = st.Config.Server.TempDir
	}
	res, err := registry.CopyImage(ctx, src, in.SourceRepository, in.Reference, dst, registry.CopyOptions{
		TargetRepo: in.TargetRepository, TargetTag: in.TargetTag, Platform: plat, TempDir: tempDir,
	})
	if err != nil {
		return argsError(fmt.Errorf("copy: %w", err))
	}
	a.audit("copy_image", srcName+"->"+dstName, in.SourceRepository, res.Digest)
	return &toolResult{
		Structured: map[string]any{
			"source": res.Source, "target": res.Target, "digest": res.Digest, "mediaType": res.MediaType,
			"blobsPushed": res.BlobsPushed, "blobsSkipped": res.BlobsSkipped, "bytesPushed": res.BytesPushed,
		},
		Text: fmt.Sprintf("Скопировано %s → %s, digest %s, блобов передано %d, пропущено %d.",
			res.Source, res.Target, res.Digest, res.BlobsPushed, res.BlobsSkipped),
	}, nil
}

type pullArgs struct {
	Source        string `json:"source"`
	Registry      string `json:"registry"`
	Repository    string `json:"repository"`
	Tag           string `json:"tag"`
	Platform      string `json:"platform"`
	ConfirmSource string `json:"confirm_source"`
}

func callPullExternal(ctx context.Context, a *App, args json.RawMessage) (*toolResult, error) {
	var in pullArgs
	if e := DecodeParams(args, &in); e != nil {
		return argsError(fmt.Errorf("%s", e.Message))
	}
	src, err := registry.ParseImageSource(in.Source)
	if err != nil {
		return argsError(err)
	}
	if err := registry.ValidateRepository(in.Repository); err != nil {
		return argsError(err)
	}
	if err := registry.ValidateTag(in.Tag); err != nil {
		return argsError(err)
	}
	plat, err := platformArg(in.Platform)
	if err != nil {
		return argsError(err)
	}
	st := a.snapshot()
	dst, dstName, err := a.pick(st, in.Registry)
	if err != nil {
		return argsError(err)
	}
	if err := a.writeAllowed(st, dst); err != nil {
		return argsError(err)
	}
	ext := a.externalImport(st)
	if !ext.IsEnabled() {
		return argsError(fmt.Errorf("import from external registries is disabled (server.externalRegistries.enabled)"))
	}
	guard := registry.NewHostGuard(ext.AllowPrivate, ext.AllowedHosts)
	if err := guard.CheckURL(src.URL); err != nil {
		return argsError(err)
	}
	srcClient, err := registry.New(registry.Options{
		Name: src.Name, URL: src.URL, HostGuard: guard, UserAgent: "regpanel-mcp/" + a.Version,
	})
	if err != nil {
		return argsError(err)
	}
	d, err := srcClient.HeadManifest(ctx, src.Repo, src.Ref)
	if err != nil {
		return argsError(fmt.Errorf("resolve source: %w", err))
	}
	if in.ConfirmSource == "" {
		return confirmationRequired("pull", d.Digest,
			fmt.Sprintf("импорт %s в %s/%s:%s", src.Reference(), dstName, in.Repository, in.Tag)), nil
	}
	if in.ConfirmSource != d.Digest {
		return confirmMismatch(d.Digest, in.ConfirmSource), nil
	}
	var tempDir string
	if st.Config != nil {
		tempDir = st.Config.Server.TempDir
	}
	res, err := registry.CopyImage(ctx, srcClient, src.Repo, src.Ref, dst, registry.CopyOptions{
		TargetRepo: in.Repository, TargetTag: in.Tag, Platform: plat, TempDir: tempDir,
	})
	if err != nil {
		return argsError(fmt.Errorf("pull: %w", err))
	}
	a.audit("pull_external", src.Name+"->"+dstName, in.Repository, res.Digest)
	return &toolResult{
		Structured: map[string]any{
			"source": res.Source, "target": res.Target, "digest": res.Digest, "mediaType": res.MediaType,
			"blobsPushed": res.BlobsPushed, "blobsSkipped": res.BlobsSkipped, "bytesPushed": res.BytesPushed,
		},
		Text: fmt.Sprintf("Импортировано %s → %s, digest %s.", res.Source, res.Target, res.Digest),
	}, nil
}

type deleteTagArgs struct {
	Registry      string `json:"registry"`
	Repository    string `json:"repository"`
	Tag           string `json:"tag"`
	ConfirmDigest string `json:"confirm_digest"`
}

func callDeleteTag(ctx context.Context, a *App, args json.RawMessage) (*toolResult, error) {
	var in deleteTagArgs
	if e := DecodeParams(args, &in); e != nil {
		return argsError(fmt.Errorf("%s", e.Message))
	}
	if err := registry.ValidateRepository(in.Repository); err != nil {
		return argsError(err)
	}
	if err := registry.ValidateTag(in.Tag); err != nil {
		return argsError(err)
	}
	st := a.snapshot()
	c, name, err := a.pick(st, in.Registry)
	if err != nil {
		return argsError(err)
	}
	if err := a.writeAllowed(st, c); err != nil {
		return argsError(err)
	}
	d, err := c.HeadManifest(ctx, in.Repository, in.Tag)
	if err != nil {
		return argsError(fmt.Errorf("resolve tag: %w", err))
	}
	if in.ConfirmDigest == "" {
		return confirmationRequired("delete_tag", d.Digest,
			fmt.Sprintf("удаление тега %s/%s:%s", name, in.Repository, in.Tag)), nil
	}
	if in.ConfirmDigest != d.Digest {
		return confirmMismatch(d.Digest, in.ConfirmDigest), nil
	}
	digest, err := c.DeleteTag(ctx, in.Repository, in.Tag)
	if err != nil {
		return argsError(fmt.Errorf("delete tag: %w", err))
	}
	if digest == "" {
		digest = d.Digest
	}
	a.audit("delete_tag", name, in.Repository, in.Tag)
	return &toolResult{
		Structured: map[string]any{"registry": name, "repository": in.Repository, "tag": in.Tag, "digest": digest, "deleted": true},
		Text:       fmt.Sprintf("Тег %s/%s:%s удалён (digest %s).", name, in.Repository, in.Tag, digest),
	}, nil
}

type deleteManifestArgs struct {
	Registry      string `json:"registry"`
	Repository    string `json:"repository"`
	Digest        string `json:"digest"`
	ConfirmDigest string `json:"confirm_digest"`
}

func callDeleteManifest(ctx context.Context, a *App, args json.RawMessage) (*toolResult, error) {
	var in deleteManifestArgs
	if e := DecodeParams(args, &in); e != nil {
		return argsError(fmt.Errorf("%s", e.Message))
	}
	if err := registry.ValidateRepository(in.Repository); err != nil {
		return argsError(err)
	}
	if err := registry.ValidateDigest(in.Digest); err != nil {
		return argsError(err)
	}
	st := a.snapshot()
	c, name, err := a.pick(st, in.Registry)
	if err != nil {
		return argsError(err)
	}
	if err := a.writeAllowed(st, c); err != nil {
		return argsError(err)
	}
	if in.ConfirmDigest == "" {
		return confirmationRequired("delete_manifest", in.Digest,
			fmt.Sprintf("удаление манифеста %s/%s@%s", name, in.Repository, in.Digest)), nil
	}
	if in.ConfirmDigest != in.Digest {
		return confirmMismatch(in.Digest, in.ConfirmDigest), nil
	}
	if err := c.DeleteManifest(ctx, in.Repository, in.Digest); err != nil {
		return argsError(fmt.Errorf("delete manifest: %w", err))
	}
	a.audit("delete_manifest", name, in.Repository, in.Digest)
	return &toolResult{
		Structured: map[string]any{"registry": name, "repository": in.Repository, "digest": in.Digest, "deleted": true},
		Text:       fmt.Sprintf("Манифест %s/%s@%s удалён.", name, in.Repository, in.Digest),
	}, nil
}

func orDash(s string) string {
	if s == "" {
		return "—"
	}
	return s
}
