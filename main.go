package main

import (
	"errors"
	"fmt"
	"io"
	"mime"
	"net/http"
	"net/smtp"
	"os"
	"regexp"
	"strconv"
	"strings"
	"time"
)

const (
	matrixURL = "https://app.matrixbooking.com/api/v1"
	// Matrix allows booking at most 7 days ahead, counted in IST.
	bookingDaysAhead = 7
	dateLayout       = "2006-01-02"
	gmailHost        = "smtp.gmail.com"
	authHint         = "Auth token is invalid or expired. Log in to the Matrix booking website and copy the new cookie into the AUTOBOOKING_SESSION_COOKIE repository secret."
)

// India has no daylight saving, so a fixed offset is exact and needs no tz database.
var ist = time.FixedZone("IST", 5*60*60+30*60)

var (
	errUnauthorized  = errors.New("unauthorized (HTTP 401)")
	bookingIDPattern = regexp.MustCompile(`"id":(\d+)`)
)

func main() {
	fmt.Println("Script execution started at", time.Now().In(ist).Format("2006-01-02 15:04:05 MST"))
	if err := run(os.Args[1:], time.Now()); err != nil {
		fmt.Println("Script execution failed:", err)
		os.Exit(1)
	}
	fmt.Println("Script execution complete")
}

func run(args []string, now time.Time) error {
	if len(args) != 1 || (args[0] != "createbooking" && args[0] != "checkin") {
		return errors.New("usage: go run . createbooking|checkin")
	}
	// A mail config mistake must not stop the booking: fall back to printing and fail the run at the end.
	m, mailErr := mailerFromEnv()
	if mailErr != nil {
		fmt.Println("email disabled:", mailErr)
	}

	daysAhead := 0
	if args[0] == "createbooking" {
		daysAhead = bookingDaysAhead
	}
	day := targetDay(now, daysAhead)
	date := day.Format(dateLayout)

	text, actionErr := act(args[0], day)
	if err := m.send(date + " " + resultText(text, actionErr)); err != nil {
		mailErr = errors.Join(mailErr, fmt.Errorf("send email: %w", err))
	}
	return errors.Join(actionErr, mailErr)
}

func resultText(text string, err error) string {
	switch {
	case errors.Is(err, errUnauthorized):
		return err.Error() + "\n" + authHint
	case err != nil:
		return err.Error()
	}
	return text
}

func targetDay(now time.Time, daysAhead int) time.Time {
	return now.In(ist).AddDate(0, 0, daysAhead)
}

func act(mode string, day time.Time) (string, error) {
	if day.Weekday() == time.Saturday || day.Weekday() == time.Sunday {
		return "Exiting as day is a weekend", nil
	}
	cookie := strings.TrimSpace(os.Getenv("AUTOBOOKING_SESSION_COOKIE"))
	if cookie == "" {
		return "", errors.New("missing env: set repository secret AUTOBOOKING_SESSION_COOKIE")
	}
	c := client{http: &http.Client{Timeout: 30 * time.Second}, baseURL: matrixURL, cookie: cookie}
	if mode == "checkin" {
		return c.checkIn()
	}
	deskID, err := strconv.ParseInt(strings.TrimSpace(os.Getenv("AUTOBOOKING_DESK_ID")), 10, 64)
	if err != nil {
		return "", errors.New("missing or invalid env: set repository secret AUTOBOOKING_DESK_ID")
	}
	return c.createBooking(day.Format(dateLayout), deskID)
}

type client struct {
	http    *http.Client
	baseURL string
	cookie  string
}

func (c client) createBooking(date string, deskID int64) (string, error) {
	payload := fmt.Sprintf(`{"timeFrom":"%[1]sT09:00:00.000","timeTo":"%[1]sT19:00:00.000","locationId":%[2]d,`+
		`"attendees":[],"extraRequests":[],"bookingGroup":{"repeatEndDate":"%[1]s"},"ownerIsAttendee":true,"source":"WEB"}`,
		date, deskID)

	status, body, err := c.do(http.MethodPost, "/booking/check", payload)
	if err == nil {
		err = statusError(status, body)
	}
	if err == nil && strings.Contains(body, "ERROR") {
		err = errors.New(body)
	}
	if err != nil {
		return "", fmt.Errorf("booking check error: %w", err)
	}

	status, body, err = c.do(http.MethodPost, "/booking", payload)
	if err == nil && status != http.StatusCreated {
		err = statusError(status, body)
		if err == nil {
			err = fmt.Errorf("HTTP %d: %s", status, body)
		}
	}
	if err != nil {
		return "", fmt.Errorf("booking error: %w", err)
	}
	return "Booking Success", nil
}

func (c client) checkIn() (string, error) {
	status, body, err := c.do(http.MethodGet, "/user/current/bookings?include=locations", "")
	if err == nil {
		err = statusError(status, body)
	}
	if err != nil {
		return "", fmt.Errorf("check-in error: %w", err)
	}

	cleaned := strings.ReplaceAll(strings.ReplaceAll(body, " ", ""), `\n`, "")
	if !strings.Contains(cleaned, `checkInStatus":"ALLOWED"`) {
		return "", errors.New("check-in failed: no eligible booking")
	}
	match := bookingIDPattern.FindStringSubmatch(cleaned)
	if match == nil {
		return "", errors.New("check-in failed: no booking id in response")
	}

	status, body, err = c.do(http.MethodPost, "/booking/"+match[1]+"/checkIn", "")
	if err == nil {
		err = statusError(status, body)
	}
	if err != nil {
		return "", fmt.Errorf("failed to check in for booking ID %s: %w", match[1], err)
	}
	return "Check-in successful", nil
}

func statusError(status int, body string) error {
	switch {
	case status == http.StatusUnauthorized:
		return fmt.Errorf("%w: %s", errUnauthorized, body)
	case status < 200 || status > 299:
		return fmt.Errorf("HTTP %d: %s", status, body)
	}
	return nil
}

func (c client) do(method, path, payload string) (int, string, error) {
	req, err := http.NewRequest(method, c.baseURL+path, strings.NewReader(payload))
	if err != nil {
		return 0, "", err
	}
	for k, v := range map[string]string{
		"sec-ch-ua-platform": "macOS",
		"referer":            "https://app.matrixbooking.com/ui/",
		"sec-ch-ua":          `Not(A:Brand";v="99", "Google Chrome";v="133", "Chromium";v="133`,
		"x-time-zone":        "Asia/Calcutta",
		"sec-ch-ua-mobile":   "?0",
		"user-agent":         "Mozilla/5.0 (Macintosh; Intel Mac OS X 10_15_7) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/133.0.0.0 Safari/537.36",
		"accept":             "application/json, text/plain, */*",
		"content-type":       "application/json;charset=UTF-8",
		"x-matrix-source":    "WEB",
		"cookie":             c.cookie,
	} {
		req.Header.Set(k, v)
	}
	resp, err := c.http.Do(req)
	if err != nil {
		return 0, "", err
	}
	defer func() { _ = resp.Body.Close() }()
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		return 0, "", fmt.Errorf("read response: %w", err)
	}
	return resp.StatusCode, string(body), nil
}

// mailer sends the result to the Gmail account itself. With no address set it only prints.
type mailer struct {
	address  string
	password string
}

func mailerFromEnv() (mailer, error) {
	m := mailer{
		address: strings.TrimSpace(os.Getenv("AUTOBOOKING_GMAIL_ADDRESS")),
		// Google shows app passwords in groups of four separated by spaces.
		password: strings.ReplaceAll(os.Getenv("AUTOBOOKING_GMAIL_APP_PASSWORD"), " ", ""),
	}
	if m.address != "" && m.password == "" {
		return mailer{}, errors.New("missing env: set repository secret AUTOBOOKING_GMAIL_APP_PASSWORD since AUTOBOOKING_GMAIL_ADDRESS is set")
	}
	return m, nil
}

func (m mailer) send(text string) error {
	fmt.Println("notify:", text)
	if m.address == "" {
		return nil
	}
	auth := smtp.PlainAuth("", m.address, m.password, gmailHost)
	return smtp.SendMail(gmailHost+":587", auth, m.address, []string{m.address}, buildMessage(m.address, text))
}

func buildMessage(address, text string) []byte {
	subject, _, _ := strings.Cut(text, "\n")
	subject = strings.TrimSpace(subject)
	if r := []rune(subject); len(r) > 120 {
		subject = string(r[:120]) + "..."
	}
	// smtp.SendMail turns bare \n into \r\n itself.
	return fmt.Appendf(nil,
		"From: Matrix booking <%[1]s>\nTo: %[1]s\nSubject: Matrix booking: %[2]s\n"+
			"MIME-Version: 1.0\nContent-Type: text/plain; charset=UTF-8\nContent-Transfer-Encoding: 8bit\n\n%[3]s\n",
		address, mime.QEncoding.Encode("utf-8", subject), text)
}
