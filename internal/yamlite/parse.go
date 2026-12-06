// Package yamlite — минимальный парсер подмножества YAML без внешних зависимостей.
//
// Поддерживается всё, что нужно для конфигурационных файлов:
//   - блочные отображения и последовательности (в т.ч. компактная форма "key:\n- item");
//   - скаляры: plain, 'single', "double" (с escape-последовательностями);
//   - блочные скаляры | и > с индикаторами chomping (-, +);
//   - flow-коллекции в одну строку: [a, b], {k: v};
//   - комментарии, маркер документа "---", BOM, CRLF.
//
// Не поддерживаются (явная ошибка): якоря/алиасы (&, *), теги (!), многодокументные
// потоки, многострочные plain-скаляры, табуляция в отступах.
//
// Скаляры не типизируются при разборе: решение принимает декодер по типу поля
// назначения. Это исключает классические ловушки YAML 1.1 ("NO" → false и т.п.).
package yamlite

import (
	"fmt"
	"strconv"
	"strings"
	"unicode/utf8"
)

// Kind — тип узла дерева.
type Kind int

const (
	NullNode Kind = iota
	ScalarNode
	MapNode
	SeqNode
)

func (k Kind) String() string {
	switch k {
	case ScalarNode:
		return "scalar"
	case MapNode:
		return "mapping"
	case SeqNode:
		return "sequence"
	default:
		return "null"
	}
}

// Node — узел дерева документа.
type Node struct {
	Kind   Kind
	Value  string // для ScalarNode
	Quoted bool   // скаляр был в кавычках или блочный (всегда строка)
	Keys   []string
	Map    map[string]*Node
	Seq    []*Node
	Line   int // номер строки (1-based) для сообщений об ошибках
}

// Get возвращает дочерний узел отображения по ключу.
func (n *Node) Get(key string) *Node {
	if n == nil || n.Kind != MapNode {
		return nil
	}
	return n.Map[key]
}

func newMap(line int) *Node { return &Node{Kind: MapNode, Map: map[string]*Node{}, Line: line} }

func (n *Node) set(key string, v *Node, line int) error {
	if _, dup := n.Map[key]; dup {
		return fmt.Errorf("line %d: duplicate key %q", line, key)
	}
	n.Keys = append(n.Keys, key)
	n.Map[key] = v
	return nil
}

// SyntaxError — ошибка разбора с номером строки.
type SyntaxError struct {
	Line int
	Msg  string
}

func (e *SyntaxError) Error() string { return fmt.Sprintf("yaml: line %d: %s", e.Line, e.Msg) }

type parser struct {
	raw []string // исходные строки (могут модифицироваться при разборе "- key: v")
	pos int
}

const maxDepth = 64

// Parse разбирает документ. Пустой документ даёт NullNode.
func Parse(data []byte) (*Node, error) {
	if !utf8.Valid(data) {
		return nil, &SyntaxError{Line: 1, Msg: "invalid UTF-8"}
	}
	s := strings.TrimPrefix(string(data), "\ufeff")
	s = strings.ReplaceAll(s, "\r\n", "\n")
	lines := strings.Split(s, "\n")
	p := &parser{raw: lines}
	// Маркеры документа и директивы.
	for i := range p.raw {
		t := strings.TrimSpace(stripComment(p.raw[i]))
		if t == "" {
			continue
		}
		if strings.HasPrefix(p.raw[i], "%") {
			return nil, &SyntaxError{Line: i + 1, Msg: "directives are not supported"}
		}
		if t == "---" {
			p.raw[i] = ""
		}
		break
	}
	for i := range p.raw {
		t := strings.TrimSpace(p.raw[i])
		if i > 0 && (t == "---" || strings.HasPrefix(t, "--- ")) && indentOf(p.raw[i]) == 0 {
			return nil, &SyntaxError{Line: i + 1, Msg: "multiple documents are not supported"}
		}
		if t == "..." && indentOf(p.raw[i]) == 0 {
			p.raw = p.raw[:i]
			break
		}
	}
	p.skipBlank()
	if p.pos >= len(p.raw) {
		return &Node{Kind: NullNode, Line: 1}, nil
	}
	ind, err := p.indent(p.pos)
	if err != nil {
		return nil, err
	}
	n, err := p.parseNode(ind, 0)
	if err != nil {
		return nil, err
	}
	p.skipBlank()
	if p.pos < len(p.raw) {
		return nil, &SyntaxError{Line: p.pos + 1, Msg: "unexpected content (bad indentation?)"}
	}
	return n, nil
}

// --- работа со строками -------------------------------------------------------

func indentOf(s string) int {
	n := 0
	for n < len(s) && s[n] == ' ' {
		n++
	}
	return n
}

func (p *parser) indent(i int) (int, error) {
	s := p.raw[i]
	n := indentOf(s)
	if n < len(s) && s[n] == '\t' {
		return 0, &SyntaxError{Line: i + 1, Msg: "tabs are not allowed in indentation"}
	}
	return n, nil
}

// content — строка без отступа и комментария.
func (p *parser) content(i int) string {
	return strings.TrimSpace(stripComment(p.raw[i]))
}

func (p *parser) skipBlank() {
	for p.pos < len(p.raw) && p.content(p.pos) == "" {
		p.pos++
	}
}

// stripComment удаляет комментарий "#", если он начинается в начале строки или после
// пробела и не находится внутри кавычек.
func stripComment(s string) string {
	inS, inD := false, false
	for i := 0; i < len(s); i++ {
		c := s[i]
		switch {
		case inD:
			if c == '\\' {
				i++
			} else if c == '"' {
				inD = false
			}
		case inS:
			if c == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					i++
				} else {
					inS = false
				}
			}
		case c == '"' && (i == 0 || isQuoteStart(s, i)):
			inD = true
		case c == '\'' && (i == 0 || isQuoteStart(s, i)):
			inS = true
		case c == '#' && (i == 0 || s[i-1] == ' ' || s[i-1] == '\t'):
			return s[:i]
		}
	}
	return s
}

// Кавычка начинает quoted-скаляр, только если перед ней разделитель структуры.
func isQuoteStart(s string, i int) bool {
	j := i - 1
	for j >= 0 && s[j] == ' ' {
		j--
	}
	if j < 0 {
		return true
	}
	switch s[j] {
	case '[', '{', ',':
		return true
	case ':', '-', '?':
		// "key: 'v'", "- 'v'" — только если между разделителем и кавычкой есть пробел
		return j < i-1
	}
	return false
}

// splitKey ищет разделитель "key: value" вне кавычек. ok=false — строка не является ключом.
func splitKey(s string) (key string, quoted bool, rest string, ok bool, err error) {
	if s == "" {
		return
	}
	if s[0] == '"' || s[0] == '\'' {
		val, n, qerr := parseQuoted(s)
		if qerr != nil {
			return "", false, "", false, qerr
		}
		after := s[n:]
		trimmed := strings.TrimLeft(after, " ")
		if strings.HasPrefix(trimmed, ":") && (len(trimmed) == 1 || trimmed[1] == ' ') {
			return val, true, strings.TrimSpace(trimmed[1:]), true, nil
		}
		return "", false, "", false, nil
	}
	if s[0] == '[' || s[0] == '{' {
		return
	}
	for i := 0; i < len(s); i++ {
		if s[i] == ':' && (i+1 == len(s) || s[i+1] == ' ') {
			k := strings.TrimSpace(s[:i])
			if k == "" {
				return
			}
			return k, false, strings.TrimSpace(s[i+1:]), true, nil
		}
	}
	return
}

func isSeqItem(c string) bool { return c == "-" || strings.HasPrefix(c, "- ") }

// --- рекурсивный спуск --------------------------------------------------------

func (p *parser) parseNode(ind, depth int) (*Node, error) {
	if depth > maxDepth {
		return nil, &SyntaxError{Line: p.pos + 1, Msg: "nesting too deep"}
	}
	p.skipBlank()
	if p.pos >= len(p.raw) {
		return &Node{Kind: NullNode, Line: p.pos}, nil
	}
	c := p.content(p.pos)
	if isSeqItem(c) {
		return p.parseSeq(ind, depth)
	}
	if _, _, _, ok, err := splitKey(c); err != nil {
		return nil, &SyntaxError{Line: p.pos + 1, Msg: err.Error()}
	} else if ok {
		return p.parseMap(ind, depth)
	}
	// Одиночный скаляр / flow-коллекция в собственной строке.
	line := p.pos + 1
	p.pos++
	n, err := parseInline(c, line)
	if err != nil {
		return nil, err
	}
	// Многострочные plain-скаляры не поддерживаем.
	p.skipBlank()
	if p.pos < len(p.raw) {
		if ni, _ := p.indent(p.pos); ni > ind {
			return nil, &SyntaxError{Line: p.pos + 1, Msg: "multi-line plain scalars are not supported; use quotes or |"}
		}
	}
	return n, nil
}

func (p *parser) parseMap(ind, depth int) (*Node, error) {
	m := newMap(p.pos + 1)
	for {
		p.skipBlank()
		if p.pos >= len(p.raw) {
			return m, nil
		}
		ci, err := p.indent(p.pos)
		if err != nil {
			return nil, err
		}
		if ci < ind {
			return m, nil
		}
		if ci > ind {
			return nil, &SyntaxError{Line: p.pos + 1, Msg: "unexpected indentation"}
		}
		c := p.content(p.pos)
		if isSeqItem(c) {
			return nil, &SyntaxError{Line: p.pos + 1, Msg: "sequence item where mapping key expected"}
		}
		key, _, rest, ok, kerr := splitKey(c)
		if kerr != nil {
			return nil, &SyntaxError{Line: p.pos + 1, Msg: kerr.Error()}
		}
		if !ok {
			return nil, &SyntaxError{Line: p.pos + 1, Msg: "expected 'key: value'"}
		}
		if strings.HasPrefix(key, "? ") || key == "<<" {
			return nil, &SyntaxError{Line: p.pos + 1, Msg: "complex keys and merge keys are not supported"}
		}
		line := p.pos + 1
		p.pos++
		v, err := p.parseValue(rest, ind, line, depth, true)
		if err != nil {
			return nil, err
		}
		if err := m.set(key, v, line); err != nil {
			return nil, &SyntaxError{Line: line, Msg: err.Error()}
		}
	}
}

// parseValue разбирает значение после "key:" или "- ".
func (p *parser) parseValue(rest string, ind, line, depth int, inMap bool) (*Node, error) {
	switch {
	case rest == "":
		p.skipBlank()
		if p.pos >= len(p.raw) {
			return &Node{Kind: NullNode, Line: line}, nil
		}
		ni, err := p.indent(p.pos)
		if err != nil {
			return nil, err
		}
		if ni > ind {
			return p.parseNode(ni, depth+1)
		}
		// Компактная последовательность на том же уровне, что и ключ.
		if inMap && ni == ind && isSeqItem(p.content(p.pos)) {
			return p.parseSeq(ind, depth+1)
		}
		return &Node{Kind: NullNode, Line: line}, nil
	case rest[0] == '|' || rest[0] == '>':
		return p.parseBlockScalar(rest, ind, line)
	case rest[0] == '&' || rest[0] == '*' || rest[0] == '!':
		return nil, &SyntaxError{Line: line, Msg: "anchors, aliases and tags are not supported"}
	default:
		return parseInline(rest, line)
	}
}

func (p *parser) parseSeq(ind, depth int) (*Node, error) {
	s := &Node{Kind: SeqNode, Line: p.pos + 1}
	for {
		p.skipBlank()
		if p.pos >= len(p.raw) {
			return s, nil
		}
		ci, err := p.indent(p.pos)
		if err != nil {
			return nil, err
		}
		if ci < ind {
			return s, nil
		}
		c := p.content(p.pos)
		if ci > ind {
			return nil, &SyntaxError{Line: p.pos + 1, Msg: "unexpected indentation"}
		}
		if !isSeqItem(c) {
			return s, nil // конец компактной последовательности, дальше идут ключи родителя
		}
		line := p.pos + 1
		rest := strings.TrimSpace(c[1:])
		_, _, _, isKey, kerr := splitKey(rest)
		if kerr != nil {
			return nil, &SyntaxError{Line: line, Msg: kerr.Error()}
		}
		if isKey || isSeqItem(rest) {
			// "- key: v" / "- - x": заменяем "-" пробелом и разбираем как вложенный блок.
			raw := p.raw[p.pos]
			dash := strings.IndexByte(raw, '-')
			p.raw[p.pos] = raw[:dash] + " " + raw[dash+1:]
			ni, _ := p.indent(p.pos)
			item, err := p.parseNode(ni, depth+1)
			if err != nil {
				return nil, err
			}
			s.Seq = append(s.Seq, item)
			continue
		}
		p.pos++
		item, err := p.parseValue(rest, ind, line, depth, false)
		if err != nil {
			return nil, err
		}
		s.Seq = append(s.Seq, item)
	}
}

func (p *parser) parseBlockScalar(header string, parentInd, line int) (*Node, error) {
	style := header[0]
	chomp := byte(0)
	explicit := 0
	for _, ch := range header[1:] {
		switch {
		case ch == '-' || ch == '+':
			chomp = byte(ch)
		case ch >= '1' && ch <= '9':
			explicit = int(ch - '0')
		case ch == ' ':
		default:
			return nil, &SyntaxError{Line: line, Msg: "invalid block scalar header"}
		}
	}
	// Собираем строки с отступом больше родительского (пустые строки входят в блок).
	var block []string
	blockInd := -1
	if explicit > 0 {
		blockInd = parentInd + explicit
	}
	for p.pos < len(p.raw) {
		r := p.raw[p.pos]
		if strings.TrimSpace(r) == "" {
			block = append(block, "")
			p.pos++
			continue
		}
		ri := indentOf(r)
		if blockInd < 0 {
			if ri <= parentInd {
				break
			}
			blockInd = ri
		}
		if ri < blockInd {
			break
		}
		block = append(block, r[blockInd:])
		p.pos++
	}
	// Хвостовые пустые строки — для chomping.
	trail := 0
	for len(block) > 0 && block[len(block)-1] == "" {
		block = block[:len(block)-1]
		trail++
	}
	var b strings.Builder
	if style == '|' {
		b.WriteString(strings.Join(block, "\n"))
	} else {
		// folded: одиночные переводы строк → пробел, пустые строки → \n
		for i, l := range block {
			if i > 0 {
				prev := block[i-1]
				switch {
				case l == "" || prev == "":
					if l == "" {
						b.WriteString("\n")
					}
				case strings.HasPrefix(l, " ") || strings.HasPrefix(prev, " "):
					b.WriteString("\n")
				default:
					b.WriteString(" ")
				}
			}
			b.WriteString(l)
		}
	}
	out := b.String()
	if len(block) > 0 {
		switch chomp {
		case '-':
		case '+':
			out += "\n" + strings.Repeat("\n", trail)
		default:
			out += "\n"
		}
	}
	return &Node{Kind: ScalarNode, Value: out, Quoted: true, Line: line}, nil
}

// --- inline-значения ----------------------------------------------------------

func parseInline(s string, line int) (*Node, error) {
	s = strings.TrimSpace(s)
	if s == "" {
		return &Node{Kind: NullNode, Line: line}, nil
	}
	switch s[0] {
	case '[', '{':
		fp := &flowParser{s: s, line: line}
		n, err := fp.value(0)
		if err != nil {
			return nil, err
		}
		fp.ws()
		if fp.i != len(fp.s) {
			return nil, &SyntaxError{Line: line, Msg: "trailing characters after flow collection"}
		}
		return n, nil
	case '"', '\'':
		v, n, err := parseQuoted(s)
		if err != nil {
			return nil, &SyntaxError{Line: line, Msg: err.Error()}
		}
		if strings.TrimSpace(s[n:]) != "" {
			return nil, &SyntaxError{Line: line, Msg: "unexpected characters after quoted scalar"}
		}
		return &Node{Kind: ScalarNode, Value: v, Quoted: true, Line: line}, nil
	case '&', '*', '!':
		return nil, &SyntaxError{Line: line, Msg: "anchors, aliases and tags are not supported"}
	case '|', '>':
		return nil, &SyntaxError{Line: line, Msg: "block scalar is not allowed here"}
	}
	if s == "~" || s == "null" || s == "Null" || s == "NULL" {
		return &Node{Kind: NullNode, Line: line}, nil
	}
	return &Node{Kind: ScalarNode, Value: s, Line: line}, nil
}

// parseQuoted разбирает скаляр в кавычках с начала s; возвращает значение и число
// потреблённых байт.
func parseQuoted(s string) (string, int, error) {
	q := s[0]
	var b strings.Builder
	for i := 1; i < len(s); i++ {
		c := s[i]
		if q == '\'' {
			if c == '\'' {
				if i+1 < len(s) && s[i+1] == '\'' {
					b.WriteByte('\'')
					i++
					continue
				}
				return b.String(), i + 1, nil
			}
			b.WriteByte(c)
			continue
		}
		switch c {
		case '"':
			return b.String(), i + 1, nil
		case '\\':
			if i+1 >= len(s) {
				return "", 0, fmt.Errorf("unterminated escape")
			}
			i++
			switch e := s[i]; e {
			case 'n':
				b.WriteByte('\n')
			case 't':
				b.WriteByte('\t')
			case 'r':
				b.WriteByte('\r')
			case '0':
				b.WriteByte(0)
			case '"', '\\', '/', ' ':
				b.WriteByte(e)
			case 'x', 'u', 'U':
				n := map[byte]int{'x': 2, 'u': 4, 'U': 8}[e]
				if i+n >= len(s) {
					return "", 0, fmt.Errorf("short \\%c escape", e)
				}
				v, err := strconv.ParseUint(s[i+1:i+1+n], 16, 32)
				if err != nil {
					return "", 0, fmt.Errorf("bad \\%c escape", e)
				}
				b.WriteRune(rune(v))
				i += n
			default:
				return "", 0, fmt.Errorf("unknown escape \\%c", e)
			}
		default:
			b.WriteByte(c)
		}
	}
	return "", 0, fmt.Errorf("unterminated quoted string")
}

type flowParser struct {
	s    string
	i    int
	line int
}

func (f *flowParser) err(msg string) error { return &SyntaxError{Line: f.line, Msg: msg} }

func (f *flowParser) ws() {
	for f.i < len(f.s) && f.s[f.i] == ' ' {
		f.i++
	}
}

func (f *flowParser) value(depth int) (*Node, error) {
	if depth > maxDepth {
		return nil, f.err("nesting too deep")
	}
	f.ws()
	if f.i >= len(f.s) {
		return nil, f.err("unexpected end of flow collection")
	}
	switch f.s[f.i] {
	case '[':
		f.i++
		n := &Node{Kind: SeqNode, Line: f.line}
		for {
			f.ws()
			if f.i < len(f.s) && f.s[f.i] == ']' {
				f.i++
				return n, nil
			}
			v, err := f.value(depth + 1)
			if err != nil {
				return nil, err
			}
			n.Seq = append(n.Seq, v)
			f.ws()
			if f.i < len(f.s) && f.s[f.i] == ',' {
				f.i++
				continue
			}
			if f.i < len(f.s) && f.s[f.i] == ']' {
				f.i++
				return n, nil
			}
			return nil, f.err("expected ',' or ']'")
		}
	case '{':
		f.i++
		n := newMap(f.line)
		for {
			f.ws()
			if f.i < len(f.s) && f.s[f.i] == '}' {
				f.i++
				return n, nil
			}
			k, err := f.scalar(true)
			if err != nil {
				return nil, err
			}
			f.ws()
			if f.i >= len(f.s) || f.s[f.i] != ':' {
				return nil, f.err("expected ':' in flow mapping")
			}
			f.i++
			v, err := f.value(depth + 1)
			if err != nil {
				return nil, err
			}
			if err := n.set(k.Value, v, f.line); err != nil {
				return nil, f.err(err.Error())
			}
			f.ws()
			if f.i < len(f.s) && f.s[f.i] == ',' {
				f.i++
				continue
			}
			if f.i < len(f.s) && f.s[f.i] == '}' {
				f.i++
				return n, nil
			}
			return nil, f.err("expected ',' or '}'")
		}
	}
	return f.scalar(false)
}

func (f *flowParser) scalar(isKey bool) (*Node, error) {
	f.ws()
	if f.i < len(f.s) && (f.s[f.i] == '"' || f.s[f.i] == '\'') {
		v, n, err := parseQuoted(f.s[f.i:])
		if err != nil {
			return nil, f.err(err.Error())
		}
		f.i += n
		return &Node{Kind: ScalarNode, Value: v, Quoted: true, Line: f.line}, nil
	}
	start := f.i
	for f.i < len(f.s) {
		c := f.s[f.i]
		if c == ',' || c == ']' || c == '}' || c == '[' || c == '{' {
			break
		}
		if c == ':' && (isKey || f.i+1 == len(f.s) || f.s[f.i+1] == ' ') {
			break
		}
		f.i++
	}
	v := strings.TrimSpace(f.s[start:f.i])
	if v == "" && !isKey {
		return nil, f.err("empty value in flow collection")
	}
	if !isKey && (v == "~" || v == "null") {
		return &Node{Kind: NullNode, Line: f.line}, nil
	}
	return &Node{Kind: ScalarNode, Value: v, Line: f.line}, nil
}
