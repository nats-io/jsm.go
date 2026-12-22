package serverdata

import (
	"encoding/json"
	"fmt"
	"strings"

	"github.com/nats-io/nats-server/v2/server"
)

const defaultPageSize = 1024

type pager[T any] struct {
	endpoint string
	limit    int
	request  func(offset int) any
	count    func(*T) int
	info     func(*T) *server.ServerInfo
}

// each passes every page of the endpoint to handle. The first page is requested from all servers, then each server
// that returned a full page is asked for its following pages directly by ID, since offsets are per server and server
// names are not unique.
func (p pager[T]) each(s *Live, handle func(*T) error) error {
	first, err := unmarshalResponses[T](s, p.request(0), fmt.Sprintf("$SYS.REQ.SERVER.PING.%s", p.endpoint))
	if err != nil {
		return err
	}

	var more []*server.ServerInfo
	for _, resp := range first {
		full := p.count(resp) >= p.limit
		if err := handle(resp); err != nil {
			return err
		}
		if info := p.info(resp); info != nil && info.ID != "" && full {
			more = append(more, info)
		}
	}

	for _, info := range more {
		subj := fmt.Sprintf("$SYS.REQ.SERVER.%s.%s", info.ID, p.endpoint)

		for offset := p.limit; ; offset += p.limit {
			raw, err := s.reqFn(p.request(offset), subj, 1, s.nc)
			if err != nil {
				return fmt.Errorf("%s request to server %s (%s) at offset %d: %w", p.endpoint, info.Name, info.ID, offset, err)
			}
			if len(raw) == 0 {
				return fmt.Errorf("no %s response from server %s (%s) at offset %d", p.endpoint, info.Name, info.ID, offset)
			}

			resp := new(T)
			if err := json.Unmarshal(raw[0], resp); err != nil {
				return fmt.Errorf("unmarshal %s response from server %s (%s): %w", p.endpoint, info.Name, info.ID, err)
			}
			full := p.count(resp) >= p.limit
			if err := handle(resp); err != nil {
				return err
			}
			if !full {
				break
			}
		}
	}

	return nil
}

func pageSize(limit int) int {
	if limit <= 0 {
		return defaultPageSize
	}
	return limit
}

func unsupportedPaging(method string, fields ...string) error {
	return fmt.Errorf("%w for %s: %s", ErrUnsupportedOption, method, strings.Join(fields, ", "))
}

func connzPagingFields(opts server.ConnzOptions) []string {
	var fields []string
	if opts.Offset != 0 {
		fields = append(fields, "offset")
	}
	switch opts.Sort {
	case "", server.ByCid, server.ByStart:
	default:
		fields = append(fields, fmt.Sprintf("sort %s", opts.Sort))
	}
	return fields
}

func connzPager(opts server.ConnzEventOptions) pager[server.ServerAPIConnzResponse] {
	opts.Limit = pageSize(opts.Limit)

	return pager[server.ServerAPIConnzResponse]{
		endpoint: "CONNZ",
		limit:    opts.Limit,
		request: func(offset int) any {
			opts.Offset = offset
			return opts
		},
		count: func(r *server.ServerAPIConnzResponse) int {
			if r.Data == nil {
				return 0
			}
			return len(r.Data.Conns)
		},
		info: func(r *server.ServerAPIConnzResponse) *server.ServerInfo { return r.Server },
	}
}

func subszPager(opts server.SubszEventOptions) pager[server.ServerAPISubszResponse] {
	opts.Limit = pageSize(opts.Limit)
	opts.Subscriptions = true

	return pager[server.ServerAPISubszResponse]{
		endpoint: "SUBSZ",
		limit:    opts.Limit,
		request: func(offset int) any {
			opts.Offset = offset
			return opts
		},
		count: func(r *server.ServerAPISubszResponse) int {
			if r.Data == nil {
				return 0
			}
			return len(r.Data.Subs)
		},
		info: func(r *server.ServerAPISubszResponse) *server.ServerInfo { return r.Server },
	}
}

func jszPager(opts server.JszEventOptions) pager[server.ServerAPIJszResponse] {
	opts.Limit = pageSize(opts.Limit)
	opts.Accounts = true

	return pager[server.ServerAPIJszResponse]{
		endpoint: "JSZ",
		limit:    opts.Limit,
		request: func(offset int) any {
			opts.Offset = offset
			return opts
		},
		count: func(r *server.ServerAPIJszResponse) int {
			if r.Data == nil {
				return 0
			}
			return len(r.Data.AccountDetails)
		},
		info: func(r *server.ServerAPIJszResponse) *server.ServerInfo { return r.Server },
	}
}
