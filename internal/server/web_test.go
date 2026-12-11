package server

import (
	"regexp"
	"sort"
	"strings"
	"testing"
)

// Словари i18n (web/i18n.js) обязаны быть полными и согласованными: en — источник,
// ru/zh — тот же набор ключей с теми же параметрами {name}. Разметка (index.html)
// и код (app.js) не должны ссылаться на несуществующие ключи, а словарь не должен
// копить неиспользуемые записи. Проверка на Go: JS-тестов в репозитории нет, а
// файлы панели доступны через webFS (go:embed).

var (
	i18nSectionRe = regexp.MustCompile(`^  (en|ru|zh): \{$`)
	i18nKeyRe     = regexp.MustCompile(`^\s*"([a-zA-Z0-9.]+)":`)
	i18nLitRe     = regexp.MustCompile(`"((?:[^"\\\n]|\\.)*)"`)
	i18nParamRe   = regexp.MustCompile(`\{[a-zA-Z]+\}`)
	i18nAttrRe    = regexp.MustCompile(`data-i18n(?:-[a-z]+)?="([a-zA-Z0-9.]+)"`)
	// t("…") — и полные ключи, и префиксы динамических сборок (t("lang.name." + lang)):
	// завершающая точка помечает префикс.
	i18nCallRe = regexp.MustCompile(`\bt\("([a-zA-Z0-9.]+)"`)
)

// parseI18n сканирует i18n.js построчно. Внутри секции языка каждая запись
// «"ключ": значение» (значение — один литерал или конкатенация через + в
// нескольких строках) запоминается как склеенный текст строковых литералов.
func parseI18n(t *testing.T, src string) map[string]map[string]string {
	t.Helper()
	dicts := map[string]map[string]string{"en": {}, "ru": {}, "zh": {}}
	lang := ""
	var key string
	var b strings.Builder
	flush := func() {
		if lang != "" && key != "" {
			if _, dup := dicts[lang][key]; dup {
				t.Errorf("%s: дубликат ключа %q", lang, key)
			}
			dicts[lang][key] = b.String()
		}
		key = ""
		b.Reset()
	}
	for _, line := range strings.Split(src, "\n") {
		if m := i18nSectionRe.FindStringSubmatch(line); m != nil {
			flush()
			lang = m[1]
			continue
		}
		if strings.HasPrefix(line, "  },") {
			flush()
			lang = ""
			continue
		}
		if lang == "" {
			continue
		}
		if km := i18nKeyRe.FindStringSubmatch(line); km != nil {
			flush()
			key = km[1]
		}
		if key == "" {
			continue // комментарий или пустая строка
		}
		for _, lit := range i18nLitRe.FindAllStringSubmatch(line, -1) {
			b.WriteString(lit[1])
		}
	}
	flush()
	for _, l := range []string{"en", "ru", "zh"} {
		if len(dicts[l]) < 50 {
			t.Fatalf("i18n.js: словарь %s распознан некорректно (%d ключей)", l, len(dicts[l]))
		}
	}
	return dicts
}

func sortedKeys(m map[string]string) []string {
	ks := make([]string, 0, len(m))
	for k := range m {
		ks = append(ks, k)
	}
	sort.Strings(ks)
	return ks
}

func TestI18nDictionariesConsistent(t *testing.T) {
	raw, err := webFS.ReadFile("web/i18n.js")
	if err != nil {
		t.Fatal(err)
	}
	dicts := parseI18n(t, string(raw))
	en := sortedKeys(dicts["en"])

	// наборы ключей ru/zh равны en
	for _, lang := range []string{"ru", "zh"} {
		got := sortedKeys(dicts[lang])
		if strings.Join(got, "\n") == strings.Join(en, "\n") {
			continue
		}
		inGot := map[string]bool{}
		for _, k := range got {
			inGot[k] = true
		}
		inEn := map[string]bool{}
		for _, k := range en {
			inEn[k] = true
		}
		var missing, extra []string
		for _, k := range en {
			if !inGot[k] {
				missing = append(missing, k)
			}
		}
		for _, k := range got {
			if !inEn[k] {
				extra = append(extra, k)
			}
		}
		t.Errorf("%s: набор ключей не совпадает с en; нет: %v; лишних: %v", lang, missing, extra)
	}

	// параметры {name} и непустота
	params := func(s string) string {
		ps := i18nParamRe.FindAllString(s, -1)
		sort.Strings(ps)
		return strings.Join(ps, ",")
	}
	for _, k := range en {
		p := params(dicts["en"][k])
		for _, lang := range []string{"ru", "zh"} {
			if params(dicts[lang][k]) != p {
				t.Errorf("%s.%s: параметры %q, в en %q", lang, k, params(dicts[lang][k]), p)
			}
		}
		for _, lang := range []string{"en", "ru", "zh"} {
			if strings.TrimSpace(dicts[lang][k]) == "" {
				t.Errorf("%s.%s: пустое значение", lang, k)
			}
		}
	}
}

func TestI18nKeysUsedAndDefined(t *testing.T) {
	raw, err := webFS.ReadFile("web/i18n.js")
	if err != nil {
		t.Fatal(err)
	}
	en := parseI18n(t, string(raw))["en"]

	html, err := webFS.ReadFile("web/index.html")
	if err != nil {
		t.Fatal(err)
	}
	app, err := webFS.ReadFile("web/app.js")
	if err != nil {
		t.Fatal(err)
	}

	// ссылки из index.html должны существовать в словаре
	for _, m := range i18nAttrRe.FindAllStringSubmatch(string(html), -1) {
		if _, ok := en[m[1]]; !ok {
			t.Errorf("index.html: ссылка на отсутствующий ключ %q", m[1])
		}
	}

	// ссылки из app.js: полные ключы — должны существовать; префиксы
	// динамических сборок ("a.b." + x) — должен быть хотя бы один ключ с таким префиксом
	prefixes := map[string]bool{}
	for _, m := range i18nCallRe.FindAllStringSubmatch(string(app), -1) {
		k := m[1]
		if strings.HasSuffix(k, ".") {
			prefixes[k] = true
			continue
		}
		if _, ok := en[k]; !ok {
			t.Errorf("app.js: ссылка на отсутствующий ключ %q", k)
		}
	}
	for p := range prefixes {
		found := false
		for k := range en {
			if strings.HasPrefix(k, p) {
				found = true
				break
			}
		}
		if !found {
			t.Errorf("app.js: динамический ключ %q* не имеет ни одной записи в словаре", p)
		}
	}

	// каждый ключ словаря используется в app.js или index.html
	combined := string(app) + "\n" + string(html)
outer:
	for _, k := range sortedKeys(en) {
		if strings.Contains(combined, `"`+k+`"`) {
			continue
		}
		for p := range prefixes { // собирался динамически
			if strings.HasPrefix(k, p) && strings.Contains(string(app), `"`+p+`"`) {
				continue outer
			}
		}
		t.Errorf("ключ %q не используется в app.js/index.html", k)
	}
}
