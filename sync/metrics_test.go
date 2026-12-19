package sync

import (
	"context"
	"fmt"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/attribute"
	sdkmetric "go.opentelemetry.io/otel/sdk/metric"
	"go.opentelemetry.io/otel/sdk/metric/metricdata"

	"github.com/celestiaorg/go-header"
	"github.com/celestiaorg/go-header/headertest"
)

func TestRecencyRequests(t *testing.T) {
	const noAdvance = "no_advance"
	for _, tc := range []struct {
		name    string
		delta   int
		err     error
		outcome string
	}{
		{"higher", 1, nil, "advanced"},
		{"same", 0, nil, noAdvance},
		{"lower", -1, nil, noAdvance},
		{"known", 0, fmt.Errorf("exchange: %w", header.ErrKnownHeader), noAdvance},
		{"failed", 0, context.DeadlineExceeded, "error"},
		{"recent", 0, nil, ""},
		{"waiter", 0, nil, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			reader := sdkmetric.NewManualReader()
			provider := sdkmetric.NewMeterProvider(sdkmetric.WithReader(reader))
			t.Cleanup(func() { require.NoError(t, provider.Shutdown(ctx)) })
			m, err := newMetrics(provider.Meter("header/sync"))
			require.NoError(t, err)
			t.Cleanup(func() { require.NoError(t, m.Close()) })

			suite := headertest.NewTestSuite(t)
			store := headertest.NewStore[*headertest.DummyHeader](t, suite, 2)
			current := suite.Head()
			current.Timestamp = time.Now().Add(-time.Hour)
			if tc.name == "recent" {
				current.Timestamp = time.Now()
			}
			s, err := NewSyncer[*headertest.DummyHeader](
				store, store, headertest.NewDummySubscriber(), WithRecencyThreshold(time.Minute),
			)
			require.NoError(t, err)
			s.metrics = m
			if tc.name == "waiter" {
				// Provide a completed shared result without scheduling concurrent callers.
				s.head.headCh = make(chan struct{})
				s.head.resHead = current
				close(s.head.headCh)
			}
			s.head.head = headFunc(func(context.Context) (*headertest.DummyHeader, error) {
				if tc.err != nil {
					return nil, tc.err
				}
				switch tc.delta {
				case 1:
					return suite.NextHeader(), nil
				case -1:
					return store.Headers[current.Height()-1], nil
				default:
					return current, nil
				}
			})
			_, updated, err := s.networkHead(ctx)
			require.NoError(t, err)
			require.Equal(t, tc.outcome == "advanced", updated)

			var data metricdata.ResourceMetrics
			require.NoError(t, reader.Collect(ctx, &data))
			var count int64
			for _, scope := range data.ScopeMetrics {
				for _, metric := range scope.Metrics {
					if metric.Name != "hdr_sync_recency_request_counter" {
						continue
					}
					sum := metric.Data.(metricdata.Sum[int64])
					require.True(t, sum.IsMonotonic)
					for _, point := range sum.DataPoints {
						require.Equal(
							t,
							attribute.NewSet(attribute.String("outcome", tc.outcome)),
							point.Attributes,
						)
						count += point.Value
					}
				}
			}
			if tc.outcome == "" {
				require.Zero(t, count)
			} else {
				require.EqualValues(t, 1, count)
			}
		})
	}
}
