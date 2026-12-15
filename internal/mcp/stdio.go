package mcp

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"sync"
)

func trimSpace(b []byte) []byte { return bytes.TrimSpace(b) }

// StdioTransport — MCP поверх stdin/stdout. В stdout идут только сообщения
// протокола (по одному JSON на строку); все логи вызывающего — в stderr.
type StdioTransport struct {
	in  io.Reader
	out io.Writer

	// notify — канал асинхронных уведомлений (tools/list_changed), чтобы
	// сообщение уходило и в простое между запросами.
	notify chan string
	wg     sync.WaitGroup
}

// NewStdioTransport создаёт транспорт. Обычно in=os.Stdin, out=os.Stdout.
func NewStdioTransport(in io.Reader, out io.Writer) *StdioTransport {
	return &StdioTransport{in: in, out: out, notify: make(chan string, 4)}
}

// NotifyToolsChanged ставит в очередь notifications/tools/list_changed.
// Не блокируется: при переполнении уведомление отбрасывается — клиент всё
// равно перезапросит tools/list при следующем вызове.
func (t *StdioTransport) NotifyToolsChanged() {
	select {
	case t.notify <- "notifications/tools/list_changed":
	default:
	}
}

// Serve блокируется до EOF/ошибки чтения. Уведомления не получают ответа.
func (t *StdioTransport) Serve(ctx context.Context, srv *Server) error {
	writeCh := make(chan []byte, 4)
	writeErr := make(chan error, 1)
	t.wg.Add(1)
	go func() {
		defer t.wg.Done()
		for b := range writeCh {
			if _, err := t.out.Write(b); err != nil {
				select {
				case writeErr <- err:
				default:
				}
				return
			}
			if _, err := t.out.Write([]byte("\n")); err != nil {
				select {
				case writeErr <- err:
				default:
				}
				return
			}
		}
	}()
	defer func() {
		close(writeCh)
		t.wg.Wait()
	}()

	enqueue := func(b []byte) bool {
		select {
		case writeCh <- b:
			return true
		case err := <-writeErr:
			_ = err
			return false
		case <-ctx.Done():
			return false
		}
	}

	// Асинхронные уведомления о смене набора инструментов.
	stopNotify := make(chan struct{})
	go func() {
		for {
			select {
			case <-ctx.Done():
				return
			case <-stopNotify:
				return
			case method := <-t.notify:
				msg, err := notificationMessage(method)
				if err != nil {
					continue
				}
				select {
				case writeCh <- msg:
				case <-ctx.Done():
					return
				case <-stopNotify:
					return
				}
			}
		}
	}()
	defer close(stopNotify)

	sc := bufio.NewScanner(t.in)
	sc.Buffer(make([]byte, 0, 64<<10), defaultMaxMessage)
	for sc.Scan() {
		if ctx.Err() != nil {
			return nil
		}
		line := sc.Bytes()
		if len(trimSpace(line)) == 0 {
			continue
		}
		req, perr := ParseMessage(line, defaultMaxMessage)
		var resp *Response
		if perr != nil {
			resp = &Response{JSONRPC: "2.0", Error: perr}
		} else {
			resp = srv.Handle(ctx, req)
		}
		if resp == nil {
			continue
		}
		b, err := json.Marshal(resp)
		if err != nil {
			return err
		}
		if !enqueue(b) {
			select {
			case err := <-writeErr:
				return err
			default:
				return ctx.Err()
			}
		}
	}
	if err := sc.Err(); err != nil {
		return fmt.Errorf("mcp: read stdin: %w", err)
	}
	return nil
}

// HandleLine — обработка одной строки (для тестов и встраивания).
func HandleLine(ctx context.Context, srv *Server, line []byte) ([]byte, error) {
	if len(trimSpace(line)) == 0 {
		return nil, nil
	}
	req, perr := ParseMessage(line, defaultMaxMessage)
	var resp *Response
	if perr != nil {
		resp = &Response{JSONRPC: "2.0", Error: perr}
	} else {
		resp = srv.Handle(ctx, req)
	}
	if resp == nil {
		return nil, nil
	}
	return json.Marshal(resp)
}
