package serversetup

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
)

func TestAWGAutoPorts(t *testing.T) {
	timeout := &retryableAWGPortError{errors.New("UDP timeout, cleaned up")}
	fatal := errors.New("AWG verification failed: cleanup failed")
	cases := []struct {
		name      string
		requested int
		results   []error
		want      []int
		wantErr   bool
	}{
		{"first works", 0, []error{nil}, []int{51820}, false},
		{"fallback works", 0, []error{timeout, nil}, []int{51820, 1234}, false},
		{"last works", 0, []error{timeout, timeout, nil}, []int{51820, 1234, 6789}, false},
		{"bounded attempts", 0, []error{timeout, timeout, timeout}, []int{51820, 1234, 6789}, true},
		{"no retry after cleanup failure", 0, []error{fatal}, []int{51820}, true},
		{"explicit port is exact", 4321, []error{timeout}, []int{4321}, true},
		{"explicit port succeeds", 1234, []error{nil}, []int{1234}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			var tried []int
			profile, err := tryAWGPorts(context.Background(), tc.requested, func(i int) (int, error) {
				return []int{51820, 1234, 6789}[i], nil
			}, func(port int) ([]byte, error) {
				tried = append(tried, port)
				attempt := len(tried) - 1
				if attempt >= len(tc.results) {
					t.Fatalf("unexpected attempt on %d", port)
				}
				return []byte("profile"), tc.results[attempt]
			}, nil)
			if !reflect.DeepEqual(tried, tc.want) || (err != nil) != tc.wantErr {
				t.Fatalf("tried=%v err=%v", tried, err)
			}
			if err == nil && string(profile) != "profile" {
				t.Fatalf("missing profile: %q", profile)
			}
		})
	}
}

func TestAWGAutoSkipsOccupiedRangeAndHonorsCancel(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var tried []int
	_, err := tryAWGPorts(ctx, 0, func(i int) (int, error) {
		return []int{0, 1234, 6789}[i], nil
	}, func(port int) ([]byte, error) {
		tried = append(tried, port)
		cancel()
		return nil, &retryableAWGPortError{errors.New("timeout")}
	}, nil)
	if !errors.Is(err, context.Canceled) || !reflect.DeepEqual(tried, []int{1234}) {
		t.Fatalf("tried=%v error=%v", tried, err)
	}
	_, err = tryAWGPorts(context.Background(), 0, func(int) (int, error) { return 0, nil }, func(int) ([]byte, error) { t.Fatal("no free ports"); return nil, nil }, nil)
	if err == nil || !strings.Contains(err.Error(), "no free") {
		t.Fatalf("wrong error: %v", err)
	}
}

func TestAWGTimeoutClassification(t *testing.T) {
	if !isAWGTimeout(context.DeadlineExceeded) || isAWGTimeout(context.Canceled) || isAWGTimeout(errors.New("unexpected exit IP")) {
		t.Fatal("retry should be limited to timeout errors, not cancellation or wrong IP")
	}
}

func TestAWGTimeoutRetryRequiresKnownAbsentHandshake(t *testing.T) {
	for _, tc := range []struct {
		err       error
		handshake bool
		queryErr  error
		retry     bool
	}{
		{context.DeadlineExceeded, false, nil, true},
		{context.DeadlineExceeded, true, nil, false},
		{context.DeadlineExceeded, false, errors.New("status unavailable"), false},
		{errors.New("invalid exit IP"), false, nil, false},
	} {
		err := classifyAWGTimeout(tc.err, tc.handshake, tc.queryErr)
		var noHandshake *noAWGHandshakeError
		if errors.As(err, &noHandshake) != tc.retry {
			t.Fatalf("retry classification: %v", err)
		}
	}
}
