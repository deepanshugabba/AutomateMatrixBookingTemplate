package main

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/http/httptest"
	"net/textproto"
	"strings"
	"testing"
	"time"
)

func TestTargetDay(t *testing.T) {
	tests := []struct {
		name    string
		now     string
		days    int
		want    string
		weekday time.Weekday
	}{
		{"on time run at 00:01 IST", "2026-11-29T18:31:00Z", 7, "2026-12-07", time.Monday},
		{"late run after midnight UTC", "2026-11-30T00:36:05Z", 7, "2026-12-07", time.Monday},
		{"23:59 IST", "2026-11-30T18:29:00Z", 7, "2026-12-07", time.Monday},
		{"late run before midnight UTC lands on Sunday", "2026-11-28T23:51:09Z", 7, "2026-12-06", time.Sunday},
		{"check-in uses IST today", "2026-11-30T03:31:00Z", 0, "2026-11-30", time.Monday},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			now, err := time.Parse(time.RFC3339, tt.now)
			if err != nil {
				t.Fatal(err)
			}
			day := targetDay(now, tt.days)
			if got := day.Format(dateLayout); got != tt.want {
				t.Errorf("date = %s, want %s", got, tt.want)
			}
			if day.Weekday() != tt.weekday {
				t.Errorf("weekday = %s, want %s", day.Weekday(), tt.weekday)
			}
		})
	}
}

type reply struct {
	status int
	body   string
}

// Same JSON the Kotlin script sent, for 2026-12-07 and desk 42.
const wantBookingPayload = `{"timeFrom":"2026-12-07T09:00:00.000","timeTo":"2026-12-07T19:00:00.000","locationId":42,` +
	`"attendees":[],"extraRequests":[],"bookingGroup":{"repeatEndDate":"2026-12-07"},"ownerIsAttendee":true,"source":"WEB"}`

func fakeMatrix(t *testing.T, replies map[string]reply) client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		for header, want := range map[string]string{
			"cookie":          "session=abc",
			"content-type":    "application/json;charset=UTF-8",
			"x-matrix-source": "WEB",
			"x-time-zone":     "Asia/Calcutta",
		} {
			if got := r.Header.Get(header); got != want {
				t.Errorf("%s: header %s = %q, want %q", r.URL.Path, header, got, want)
			}
		}
		body, err := io.ReadAll(r.Body)
		if err != nil {
			t.Fatal(err)
		}
		wantBody := ""
		if r.URL.Path == "/booking" || r.URL.Path == "/booking/check" {
			wantBody = wantBookingPayload
		}
		if string(body) != wantBody {
			t.Errorf("%s: body = %s, want %s", r.URL.Path, body, wantBody)
		}
		if r.Method == http.MethodGet && r.URL.RawQuery != "include=locations" {
			t.Errorf("%s: query = %q", r.URL.Path, r.URL.RawQuery)
		}
		rep, ok := replies[r.Method+" "+r.URL.Path]
		if !ok {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			w.WriteHeader(http.StatusNotFound)
			return
		}
		w.WriteHeader(rep.status)
		_, _ = w.Write([]byte(rep.body))
	}))
	t.Cleanup(srv.Close)
	return client{http: srv.Client(), baseURL: srv.URL, cookie: "session=abc"}
}

func TestCreateBooking(t *testing.T) {
	tooFar := `{"status":"ERROR","msg":"Bookings for this desk may not be beyond Monday 7 December 2026"}`
	tests := []struct {
		name         string
		replies      map[string]reply
		want         string
		wantErr      string
		unauthorized bool
	}{
		{
			name: "success",
			replies: map[string]reply{
				"POST /booking/check": {200, `{"status":"OK"}`},
				"POST /booking":       {201, `{}`},
			},
			want: "Booking Success",
		},
		{
			name:    "check returns ERROR body",
			replies: map[string]reply{"POST /booking/check": {200, tooFar}},
			wantErr: "booking check error: " + tooFar,
		},
		{
			name:         "expired cookie",
			replies:      map[string]reply{"POST /booking/check": {401, `{}`}},
			wantErr:      "booking check error: unauthorized",
			unauthorized: true,
		},
		{
			name: "booking rejected",
			replies: map[string]reply{
				"POST /booking/check": {200, `{"status":"OK"}`},
				"POST /booking":       {409, `{"msg":"taken"}`},
			},
			wantErr: `booking error: HTTP 409: {"msg":"taken"}`,
		},
		{
			name: "booking returns 200 instead of 201",
			replies: map[string]reply{
				"POST /booking/check": {200, `{"status":"OK"}`},
				"POST /booking":       {200, `{}`},
			},
			wantErr: "booking error: HTTP 200",
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := fakeMatrix(t, tt.replies).createBooking("2026-12-07", 42)
			checkResult(t, got, err, tt.want, tt.wantErr)
			if got := errors.Is(err, errUnauthorized); got != tt.unauthorized {
				t.Errorf("errors.Is(err, errUnauthorized) = %v, want %v", got, tt.unauthorized)
			}
		})
	}
}

func TestCheckIn(t *testing.T) {
	allowed := `{"id": 555, "checkInStatus": "ALLOWED"}`
	tests := []struct {
		name    string
		replies map[string]reply
		want    string
		wantErr string
	}{
		{
			name: "success",
			replies: map[string]reply{
				"GET /user/current/bookings": {200, allowed},
				"POST /booking/555/checkIn":  {200, `{}`},
			},
			want: "Check-in successful",
		},
		{
			name:    "no eligible booking",
			replies: map[string]reply{"GET /user/current/bookings": {200, `{"id":555,"checkInStatus":"TOO_EARLY"}`}},
			wantErr: "no eligible booking",
		},
		{
			name: "check-in rejected",
			replies: map[string]reply{
				"GET /user/current/bookings": {200, allowed},
				"POST /booking/555/checkIn":  {400, `{"msg":"no"}`},
			},
			wantErr: `failed to check in for booking ID 555: HTTP 400`,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			got, err := fakeMatrix(t, tt.replies).checkIn()
			checkResult(t, got, err, tt.want, tt.wantErr)
		})
	}
}

func checkResult(t *testing.T, got string, err error, want, wantErr string) {
	t.Helper()
	if wantErr == "" {
		if err != nil || got != want {
			t.Fatalf("got (%q, %v), want (%q, nil)", got, err, want)
		}
		return
	}
	if err == nil || !strings.Contains(err.Error(), wantErr) {
		t.Fatalf("err = %v, want it to contain %q", err, wantErr)
	}
}

func TestBuildMessage(t *testing.T) {
	// Pass the message through the same DotWriter smtp.SendMail uses, to check the bytes Gmail receives.
	var wire bytes.Buffer
	bw := bufio.NewWriter(&wire)
	dw := textproto.NewWriter(bw).DotWriter()
	body := "2026-12-07 booking check error: unauthorized: {\"a\":1}\r\n" + authHint
	if _, err := dw.Write(buildMessage("me@gmail.com", body)); err != nil {
		t.Fatal(err)
	}
	if err := dw.Close(); err != nil {
		t.Fatal(err)
	}
	if err := bw.Flush(); err != nil {
		t.Fatal(err)
	}
	want := "From: Matrix booking <me@gmail.com>\r\n" +
		"To: me@gmail.com\r\n" +
		"Subject: Matrix booking: 2026-12-07 booking check error: unauthorized: {\"a\":1}\r\n" +
		"MIME-Version: 1.0\r\n" +
		"Content-Type: text/plain; charset=UTF-8\r\n" +
		"Content-Transfer-Encoding: 8bit\r\n" +
		"\r\n" +
		"2026-12-07 booking check error: unauthorized: {\"a\":1}\r\n" +
		authHint + "\r\n" +
		".\r\n"
	if wire.String() != want {
		t.Errorf("wire message =\n%q\nwant\n%q", wire.String(), want)
	}
}

func TestBuildMessageEncodesLongNonASCIISubject(t *testing.T) {
	msg := string(buildMessage("me@gmail.com", strings.Repeat("é", 130)))
	_, rest, _ := strings.Cut(msg, "Subject: ")
	encoded, _, _ := strings.Cut(rest, "\n")
	if !strings.HasPrefix(encoded, "Matrix booking: =?utf-8?q?") {
		t.Fatalf("subject not MIME encoded: %s", encoded)
	}
	decoded, err := new(mime.WordDecoder).DecodeHeader(encoded)
	if err != nil {
		t.Fatal(err)
	}
	if want := "Matrix booking: " + strings.Repeat("é", 120) + "..."; decoded != want {
		t.Errorf("decoded subject = %q, want %q", decoded, want)
	}
}

func TestResultText(t *testing.T) {
	if got := resultText("Booking Success", nil); got != "Booking Success" {
		t.Errorf("success text = %q", got)
	}
	if got := resultText("", errors.New("boom")); got != "boom" {
		t.Errorf("error text = %q", got)
	}
	unauth := fmt.Errorf("booking check error: %w", errUnauthorized)
	if got := resultText("", unauth); !strings.HasSuffix(got, "\n"+authHint) {
		t.Errorf("401 text missing hint: %q", got)
	}
}

func TestRun(t *testing.T) {
	t.Setenv("AUTOBOOKING_SESSION_COOKIE", "")
	t.Setenv("AUTOBOOKING_GMAIL_ADDRESS", "")
	t.Setenv("AUTOBOOKING_GMAIL_APP_PASSWORD", "")
	saturdayTarget := time.Date(2026, 11, 28, 0, 0, 0, 0, time.UTC) // IST 28 Nov + 7 = Sat 5 Dec
	mondayTarget := time.Date(2026, 11, 30, 0, 36, 0, 0, time.UTC)  // IST 30 Nov + 7 = Mon 7 Dec

	if err := run([]string{"bogus"}, mondayTarget); err == nil || !strings.Contains(err.Error(), "usage") {
		t.Errorf("bad mode: err = %v, want usage error", err)
	}
	if err := run([]string{"createbooking"}, saturdayTarget); err != nil {
		t.Errorf("weekend: err = %v, want nil", err)
	}

	// Broken mail config must not stop the action: both errors come back.
	t.Setenv("AUTOBOOKING_GMAIL_ADDRESS", "me@gmail.com")
	err := run([]string{"createbooking"}, mondayTarget)
	if err == nil || !strings.Contains(err.Error(), "AUTOBOOKING_SESSION_COOKIE") ||
		!strings.Contains(err.Error(), "AUTOBOOKING_GMAIL_APP_PASSWORD") {
		t.Errorf("err = %v, want both the cookie and mail config errors", err)
	}
}

func TestMailerFromEnv(t *testing.T) {
	t.Setenv("AUTOBOOKING_GMAIL_ADDRESS", "me@gmail.com")
	t.Setenv("AUTOBOOKING_GMAIL_APP_PASSWORD", "")
	if _, err := mailerFromEnv(); err == nil {
		t.Error("want error when address is set without password")
	}
	t.Setenv("AUTOBOOKING_GMAIL_APP_PASSWORD", "abcd efgh ijkl mnop")
	m, err := mailerFromEnv()
	if err != nil || m.password != "abcdefghijklmnop" {
		t.Errorf("got (%+v, %v), want password without spaces", m, err)
	}
}
