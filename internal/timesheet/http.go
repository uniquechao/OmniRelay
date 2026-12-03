package timesheet

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"mime"
	"net/http"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/uniquechao/OmniRelay/internal/identity"
)

func (s *Service) Register(mux *http.ServeMux, auth func(http.ResponseWriter, *http.Request, identity.SessionPolicy) (identity.Principal, bool)) {
	const base = "/api/v1/timesheets"
	handle := func(method, path string, run func(http.ResponseWriter, *http.Request, identity.Principal) (any, error)) {
		mux.HandleFunc(method+" "+base+path, func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Cache-Control", "no-store")
			policy := identity.ValidateSession
			if method != "GET" {
				policy = identity.RefreshSessionWithCSRF
			}
			actor, ok := auth(w, r, policy)
			if !ok {
				return
			}
			ctx, cancel := context.WithTimeout(r.Context(), 25*time.Second)
			defer cancel()
			value, err := run(w, r.WithContext(ctx), actor)
			status := http.StatusOK
			if err != nil {
				switch {
				case errors.Is(err, errInput), errors.Is(err, errCapacity), errors.Is(err, errExempt):
					status = http.StatusBadRequest
				case errors.Is(err, errForbidden):
					status = http.StatusForbidden
				case errors.Is(err, errConflict):
					status = http.StatusConflict
				default:
					status = http.StatusInternalServerError
					slog.Error("timesheet request failed", "operation", path, "error", err)
					err = errors.New("工时日报服务暂不可用。")
				}
				value = map[string]string{"message": err.Error()}
			}
			w.Header().Set("Content-Type", "application/json; charset=utf-8")
			w.WriteHeader(status)
			_ = json.NewEncoder(w).Encode(value)
		})
	}
	handle("GET", "/report", func(_ http.ResponseWriter, r *http.Request, actor identity.Principal) (any, error) {
		day, err := parseDay(r.URL.Query().Get("day"))
		if err != nil {
			return nil, err
		}
		out := report{}
		err = s.read(r.Context(), func(tx pgx.Tx) error {
			out, err = s.report(r.Context(), tx, actor, day)
			return err
		})
		return out, err
	})
	handle("GET", "/calendar", func(_ http.ResponseWriter, r *http.Request, actor identity.Principal) (any, error) {
		month, err := parseDay(r.URL.Query().Get("month") + "-01")
		if err != nil {
			return nil, err
		}
		var out []calendarDay
		err = s.read(r.Context(), func(tx pgx.Tx) error {
			out, err = s.calendar(r.Context(), tx, actor, month)
			return err
		})
		return out, err
	})
	for _, path := range []string{"/draft", "/submit"} {
		handle("POST", path, func(w http.ResponseWriter, r *http.Request, actor identity.Principal) (any, error) {
			input, err := decode[submission](w, r)
			if err != nil {
				return nil, err
			}
			return s.saveReport(r.Context(), actor, input, path == "/submit")
		})
	}
	handle("POST", "/correct", func(w http.ResponseWriter, r *http.Request, actor identity.Principal) (any, error) {
		input, err := decode[correction](w, r)
		if err != nil {
			return nil, err
		}
		return s.correct(r.Context(), actor, input)
	})
	handle("GET", "/scope", func(_ http.ResponseWriter, r *http.Request, actor identity.Principal) (any, error) {
		var out configuration
		err := s.read(r.Context(), func(tx pgx.Tx) error {
			var err error
			out, err = s.scope(r.Context(), tx, actor)
			return err
		})
		return out, err
	})
	handle("PUT", "/scope", func(w http.ResponseWriter, r *http.Request, actor identity.Principal) (any, error) {
		input, err := decode[scopeUpdate](w, r)
		if err != nil {
			return nil, err
		}
		return s.updateScope(r.Context(), actor, input)
	})
	handle("GET", "/review/projects", func(_ http.ResponseWriter, r *http.Request, actor identity.Principal) (any, error) {
		ctx := r.Context()
		var out []project
		err := s.read(ctx, func(tx pgx.Tx) error {
			admin, err := isAdmin(ctx, tx, actor)
			if err != nil {
				return err
			}
			out, err = s.projects(ctx, tx, actor, true)
			if err == nil && !admin && len(out) == 0 {
				return errForbidden
			}
			return err
		})
		return out, err
	})
	handle("GET", "/review/totals", func(_ http.ResponseWriter, r *http.Request, actor identity.Principal) (any, error) {
		q := r.URL.Query()
		window, err := parseRange(q.Get("project"), q.Get("start"), q.Get("end"))
		if err != nil {
			return nil, err
		}
		var out totals
		err = s.read(r.Context(), func(tx pgx.Tx) error {
			out, err = s.totals(r.Context(), tx, actor, window)
			return err
		})
		return out, err
	})
	entries := func(projectView bool) func(http.ResponseWriter, *http.Request, identity.Principal) (any, error) {
		return func(_ http.ResponseWriter, r *http.Request, actor identity.Principal) (any, error) {
			q := r.URL.Query()
			window, err := parseRange(q.Get("project"), q.Get("start"), q.Get("end"))
			if err != nil {
				return nil, err
			}
			offset, err1 := strconv.Atoi(q.Get("offset"))
			limit, err2 := strconv.Atoi(q.Get("limit"))
			if err1 != nil || err2 != nil || offset < 0 || offset > 1_000_000 || (limit != 10 && limit != 20 && limit != 50) {
				return nil, errInput
			}
			search := strings.TrimSpace(q.Get("q"))
			if (!projectView && search != "") || utf8.RuneCountInString(search) > 200 {
				return nil, errInput
			}
			page := paging{Search: search, Status: q.Get("status"), Sort: q.Get("sort"), Direction: q.Get("dir"), Offset: offset, Limit: limit, ProjectView: projectView}
			var out reviewPage
			err = s.read(r.Context(), func(tx pgx.Tx) error {
				out, err = s.reviewEntries(r.Context(), tx, actor, window, page)
				return err
			})
			return out, err
		}
	}
	handle("GET", "/review/entries", entries(false))
	handle("GET", "/project-entries", entries(true))
	handle("POST", "/review/decision", func(w http.ResponseWriter, r *http.Request, actor identity.Principal) (any, error) {
		input, err := decode[decision](w, r)
		if err != nil {
			return nil, err
		}
		count, err := s.decide(r.Context(), actor, input)
		return map[string]int{"count": count}, err
	})
}
func decode[T any](w http.ResponseWriter, r *http.Request) (T, error) {
	var value T
	media, _, err := mime.ParseMediaType(r.Header.Get("Content-Type"))
	if err != nil || media != "application/json" {
		return value, errInput
	}
	reader := json.NewDecoder(http.MaxBytesReader(w, r.Body, 4<<20))
	reader.DisallowUnknownFields()
	if err = reader.Decode(&value); err != nil {
		return value, errInput
	}
	if err = reader.Decode(new(any)); err != io.EOF {
		return value, errInput
	}
	return value, nil
}
