package services

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/meet-when/meet-when/internal/models"
	"github.com/meet-when/meet-when/internal/repository"
)

// tokenReply is one scripted response from the fake Google token endpoint.
type tokenReply struct {
	status int
	body   string
}

var (
	tokenOK          = tokenReply{http.StatusOK, `{"access_token":"fresh","expires_in":3600}`}
	tokenUnavailable = tokenReply{http.StatusServiceUnavailable, `{"error":"internal_failure"}`}
	tokenInvalidGrnt = tokenReply{http.StatusBadRequest, `{"error":"invalid_grant","error_description":"Token has been expired or revoked."}`}
)

// fakeGoogle is a scripted Google token + freeBusy server. Token replies are
// served in order; the last reply repeats once the script is exhausted.
type fakeGoogle struct {
	tokenReplies []tokenReply
	tokenHits    atomic.Int32
	// tokenHit, if set, receives a non-blocking signal on each token request.
	tokenHit      chan struct{}
	freeBusyReply tokenReply
	freeBusyHits  atomic.Int32
	// calendarListReply answers calendarList; unset means 404.
	calendarListReply tokenReply
	calendarListHits  atomic.Int32
}

func (f *fakeGoogle) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("/token", func(w http.ResponseWriter, r *http.Request) {
		n := int(f.tokenHits.Add(1)) - 1
		if f.tokenHit != nil {
			select {
			case f.tokenHit <- struct{}{}:
			default:
			}
		}
		if n >= len(f.tokenReplies) {
			n = len(f.tokenReplies) - 1
		}
		reply := f.tokenReplies[n]
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(reply.status)
		_, _ = w.Write([]byte(reply.body))
	})
	mux.HandleFunc("/calendar/v3/freeBusy", func(w http.ResponseWriter, r *http.Request) {
		f.freeBusyHits.Add(1)
		reply := f.freeBusyReply
		if reply.status == 0 {
			reply = tokenReply{http.StatusOK, `{"calendars":{}}`}
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(reply.status)
		_, _ = w.Write([]byte(reply.body))
	})
	mux.HandleFunc("/calendar/v3/users/me/calendarList", func(w http.ResponseWriter, r *http.Request) {
		f.calendarListHits.Add(1)
		reply := f.calendarListReply
		if reply.status == 0 {
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(reply.status)
		_, _ = w.Write([]byte(reply.body))
	})
	return mux
}

// seedExpiredGoogleConnection seeds a Google connection whose token is
// expired (forcing a refresh) with nCalendars provider calendars under it.
func seedExpiredGoogleConnection(t *testing.T, repos *repository.Repositories, nCalendars int) (*models.Host, *models.CalendarConnection) {
	t.Helper()
	ctx := context.Background()
	host, conn := seedHostAndConnection(t, repos, models.CalendarProviderGoogle, "stale", "")
	conn.TokenExpiry = nil
	if err := repos.Calendar.Update(ctx, conn); err != nil {
		t.Fatalf("expire token: %v", err)
	}
	for i := 0; i < nCalendars; i++ {
		id := string(rune('a'+i)) + "@example.com"
		if _, err := repos.ProviderCalendar.UpsertFromProvider(ctx, conn.ID, id, id, "", i == 0, true); err != nil {
			t.Fatalf("seed provider calendar: %v", err)
		}
	}
	return host, conn
}

func TestRefreshGoogleToken_ShouldReturnTransientErrorOnServerError(t *testing.T) {
	fake := &fakeGoogle{tokenReplies: []tokenReply{tokenUnavailable}}
	repos, cal := newGoogleFakeCalendarService(t, fake.handler())
	_, conn := seedExpiredGoogleConnection(t, repos, 0)

	err := cal.refreshGoogleToken(context.Background(), conn)

	if !errors.Is(err, ErrCalendarTransient) {
		t.Fatalf("want error wrapping ErrCalendarTransient, got %v", err)
	}
	if errors.Is(err, ErrCalendarAuth) {
		t.Fatalf("transient error must not also be ErrCalendarAuth: %v", err)
	}
}

func TestRefreshGoogleToken_ShouldReturnAuthErrorOnInvalidGrant(t *testing.T) {
	for _, reply := range []tokenReply{
		tokenInvalidGrnt,
		{http.StatusUnauthorized, `{"error":"unauthorized_client"}`},
		{http.StatusUnauthorized, `{"error":"invalid_client"}`},
	} {
		fake := &fakeGoogle{tokenReplies: []tokenReply{reply}}
		repos, cal := newGoogleFakeCalendarService(t, fake.handler())
		_, conn := seedExpiredGoogleConnection(t, repos, 0)

		err := cal.refreshGoogleToken(context.Background(), conn)

		if !errors.Is(err, ErrCalendarAuth) {
			t.Errorf("reply %d %s: want ErrCalendarAuth, got %v", reply.status, reply.body, err)
		}
	}
}

func TestRefreshGoogleToken_ShouldReturnPlainErrorOnOtherClientError(t *testing.T) {
	fake := &fakeGoogle{tokenReplies: []tokenReply{{http.StatusBadRequest, `{"error":"invalid_request"}`}}}
	repos, cal := newGoogleFakeCalendarService(t, fake.handler())
	_, conn := seedExpiredGoogleConnection(t, repos, 0)

	err := cal.refreshGoogleToken(context.Background(), conn)

	if err == nil || errors.Is(err, ErrCalendarAuth) || errors.Is(err, ErrCalendarTransient) {
		t.Fatalf("want plain error (neither auth nor transient), got %v", err)
	}
	for _, want := range []string{"400", "invalid_request"} {
		if !strings.Contains(err.Error(), want) {
			t.Errorf("error %q should mention %q", err.Error(), want)
		}
	}
}

func TestRefreshGoogleToken_ShouldReturnTransientErrorOnClientTimeout(t *testing.T) {
	release := make(chan struct{})
	handler := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		<-release
	})
	repos, cal := newGoogleFakeCalendarService(t, handler)
	// Registered after the server's cleanup, so it runs first and unblocks
	// the handler before srv.Close waits on it.
	t.Cleanup(func() { close(release) })
	cal.httpClient.Timeout = 50 * time.Millisecond
	_, conn := seedExpiredGoogleConnection(t, repos, 0)

	err := cal.refreshGoogleToken(context.Background(), conn)

	if !errors.Is(err, ErrCalendarTransient) {
		t.Fatalf("want ErrCalendarTransient on client timeout, got %v", err)
	}
}

func TestNewCalendarService_ShouldUseHTTPClientWithTokenTimeout(t *testing.T) {
	_, _, cal := setupServiceTestDB(t)
	if cal.httpClient == http.DefaultClient || cal.httpClient.Timeout != 15*time.Second {
		t.Fatalf("want dedicated http client with 15s timeout, got %+v", cal.httpClient)
	}
}

func TestRefreshGoogleToken_ShouldRetryTransientFailureAndSucceed(t *testing.T) {
	fake := &fakeGoogle{tokenReplies: []tokenReply{tokenUnavailable, tokenOK}}
	repos, cal := newGoogleFakeCalendarService(t, fake.handler())
	_, conn := seedExpiredGoogleConnection(t, repos, 0)

	if err := cal.refreshGoogleToken(withTokenRetry(context.Background()), conn); err != nil {
		t.Fatalf("want success after one retry, got %v", err)
	}
	if got := fake.tokenHits.Load(); got != 2 {
		t.Errorf("want 2 token endpoint hits, got %d", got)
	}
	if conn.AccessToken != "fresh" {
		t.Errorf("want refreshed access token, got %q", conn.AccessToken)
	}
}

func TestRefreshGoogleToken_ShouldGiveUpAfterThreeTransientAttempts(t *testing.T) {
	fake := &fakeGoogle{tokenReplies: []tokenReply{tokenUnavailable}}
	repos, cal := newGoogleFakeCalendarService(t, fake.handler())
	_, conn := seedExpiredGoogleConnection(t, repos, 0)

	err := cal.refreshGoogleToken(withTokenRetry(context.Background()), conn)

	if !errors.Is(err, ErrCalendarTransient) {
		t.Fatalf("want ErrCalendarTransient, got %v", err)
	}
	if got := fake.tokenHits.Load(); got != 3 {
		t.Errorf("want 3 token endpoint hits, got %d", got)
	}
}

func TestRefreshGoogleToken_ShouldNotRetryAuthOrOtherErrors(t *testing.T) {
	for _, reply := range []tokenReply{tokenInvalidGrnt, {http.StatusBadRequest, `{"error":"invalid_request"}`}} {
		fake := &fakeGoogle{tokenReplies: []tokenReply{reply}}
		repos, cal := newGoogleFakeCalendarService(t, fake.handler())
		_, conn := seedExpiredGoogleConnection(t, repos, 0)

		_ = cal.refreshGoogleToken(withTokenRetry(context.Background()), conn)

		if got := fake.tokenHits.Load(); got != 1 {
			t.Errorf("reply %s: want 1 token endpoint hit, got %d", reply.body, got)
		}
	}
}

func TestRefreshGoogleToken_ShouldStopRetryingWhenContextCancelled(t *testing.T) {
	fake := &fakeGoogle{tokenReplies: []tokenReply{tokenUnavailable}}
	repos, cal := newGoogleFakeCalendarService(t, fake.handler())
	cal.tokenRetryBackoff = []time.Duration{time.Hour, time.Hour}
	_, conn := seedExpiredGoogleConnection(t, repos, 0)
	ctx, cancel := context.WithTimeout(withTokenRetry(context.Background()), 50*time.Millisecond)
	defer cancel()

	started := time.Now()
	err := cal.refreshGoogleToken(ctx, conn)

	if time.Since(started) > 5*time.Second {
		t.Fatalf("backoff ignored context cancellation")
	}
	if !errors.Is(err, ErrCalendarTransient) {
		t.Errorf("want ErrCalendarTransient, got %v", err)
	}
	if got := fake.tokenHits.Load(); got != 1 {
		t.Errorf("want 1 token endpoint hit before cancellation, got %d", got)
	}
}

// googleAPIReplying returns a handler answering every Calendar API call with
// the given status and body.
func googleAPIReplying(status int, body string) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	})
}

func TestGoogleAPICalls_ShouldReturnTransientErrorOnRetryableStatus(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	calls := map[string]func(*CalendarService, *models.CalendarConnection) error{
		"freeBusy single": func(cal *CalendarService, conn *models.CalendarConnection) error {
			_, err := cal.getGoogleBusyTimes(ctx, conn, now, now.Add(time.Hour))
			return err
		},
		"freeBusy multi": func(cal *CalendarService, conn *models.CalendarConnection) error {
			_, err := cal.getGoogleBusyTimesMulti(ctx, conn, []string{"a@example.com"}, now, now.Add(time.Hour))
			return err
		},
		"calendarList": func(cal *CalendarService, conn *models.CalendarConnection) error {
			_, err := cal.listGoogleCalendars(ctx, conn)
			return err
		},
	}
	for name, call := range calls {
		for _, status := range []int{http.StatusServiceUnavailable, http.StatusInternalServerError, http.StatusTooManyRequests, http.StatusRequestTimeout} {
			repos, cal := newGoogleFakeCalendarService(t, googleAPIReplying(status, `{"error":{"code":503}}`))
			_, conn := seedHostAndConnection(t, repos, models.CalendarProviderGoogle, "tok", "")

			err := call(cal, conn)

			if !errors.Is(err, ErrCalendarTransient) || errors.Is(err, ErrCalendarAuth) {
				t.Errorf("%s status %d: want transient (not auth) error, got %v", name, status, err)
			}
		}
		repos, cal := newGoogleFakeCalendarService(t, googleAPIReplying(http.StatusUnauthorized, `{}`))
		_, conn := seedHostAndConnection(t, repos, models.CalendarProviderGoogle, "tok", "")
		if err := call(cal, conn); !errors.Is(err, ErrCalendarAuth) {
			t.Errorf("%s status 401: want ErrCalendarAuth, got %v", name, err)
		}
	}
}

func TestGoogleAPICalls_ShouldReturnTransientErrorOnTransportFailure(t *testing.T) {
	ctx := context.Background()
	now := time.Now()
	repos, cal := newGoogleFakeCalendarService(t, googleAPIReplying(http.StatusOK, `{}`))
	cal.googleAPIBase = "http://127.0.0.1:1/calendar/v3" // nothing listens on port 1
	_, conn := seedHostAndConnection(t, repos, models.CalendarProviderGoogle, "tok", "")

	_, errSingle := cal.getGoogleBusyTimes(ctx, conn, now, now.Add(time.Hour))
	_, errMulti := cal.getGoogleBusyTimesMulti(ctx, conn, []string{"a@example.com"}, now, now.Add(time.Hour))
	_, errList := cal.listGoogleCalendars(ctx, conn)

	for name, err := range map[string]error{"freeBusy single": errSingle, "freeBusy multi": errMulti, "calendarList": errList} {
		if !errors.Is(err, ErrCalendarTransient) {
			t.Errorf("%s: want ErrCalendarTransient on transport failure, got %v", name, err)
		}
	}
}
