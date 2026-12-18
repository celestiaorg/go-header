package sync

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/ipfs/go-datastore"
	dssync "github.com/ipfs/go-datastore/sync"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
	"go.opentelemetry.io/otel/codes"
	"go.opentelemetry.io/otel/trace"

	"github.com/celestiaorg/go-header/headertest"
	"github.com/celestiaorg/go-header/internal/otelattr"
	"github.com/celestiaorg/go-header/store"
)

func TestSyncer_TailHashOverHeight(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
	t.Cleanup(cancel)

	remoteStore := headertest.NewStore[*headertest.DummyHeader](t, headertest.NewTestSuite(t), 100)

	ds := dssync.MutexWrap(datastore.NewMapDatastore())
	localStore, err := store.NewStore[*headertest.DummyHeader](
		ds,
		store.WithWriteBatchSize(1),
	)
	require.NoError(t, err)
	err = localStore.Start(ctx)
	require.NoError(t, err)

	startFrom, err := remoteStore.GetByHeight(ctx, 50)
	require.NoError(t, err)

	syncer, err := NewSyncer[*headertest.DummyHeader](
		remoteStore,
		localStore,
		headertest.NewDummySubscriber(),
		WithBlockTime(headertest.HeaderTime),
		WithSyncFromHash(startFrom.Hash().String()),
	)
	require.NoError(t, err)

	err = syncer.Start(ctx)
	require.NoError(t, err)
	time.Sleep(time.Millisecond * 10)
	err = syncer.SyncWait(ctx)
	require.NoError(t, err)

	tail, err := localStore.Tail(ctx)
	require.NoError(t, err)
	assert.EqualValues(t, 50, tail.Height())

	err = syncer.Stop(ctx)
	require.NoError(t, err)

	syncer.Params.SyncFromHeight = 99

	err = syncer.Start(ctx)
	require.NoError(t, err)
	time.Sleep(time.Millisecond * 10)

	tail, err = localStore.Tail(ctx)
	require.NoError(t, err)
	assert.EqualValues(t, 50, tail.Height())
}

func TestSyncer_TailEstimation(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*50)
	t.Cleanup(cancel)

	suite := headertest.NewTestSuite(t)
	remoteStore := headertest.NewStore[*headertest.DummyHeader](t, suite, 100)

	ds := dssync.MutexWrap(datastore.NewMapDatastore())
	localStore, err := store.NewStore[*headertest.DummyHeader](
		ds,
		store.WithWriteBatchSize(1),
	)
	require.NoError(t, err)
	err = localStore.Start(ctx)
	require.NoError(t, err)

	syncer, err := NewSyncer[*headertest.DummyHeader](
		remoteStore,
		localStore,
		headertest.NewDummySubscriber(),
		WithBlockTime(headertest.HeaderTime),
		WithPruningWindow(time.Nanosecond*50),
	)
	require.NoError(t, err)

	err = syncer.Start(ctx)
	require.NoError(t, err)
	time.Sleep(time.Millisecond * 10)
	err = syncer.SyncWait(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 100, syncer.State().Height)

	tail, err := localStore.Tail(ctx)
	require.NoError(t, err)
	require.EqualValues(t, tail.Height(), 1)

	// simulate new head
	err = remoteStore.Append(ctx, suite.NextHeader())
	require.NoError(t, err)

	// trigger recency check
	head, err := syncer.Head(ctx)
	require.NoError(t, err)
	require.Equal(t, head.Height(), remoteStore.Height())

	tail, err = localStore.Tail(ctx)
	require.NoError(t, err)
	require.EqualValues(t, 51, tail.Height())
}

func TestSyncer_HeadTracingPruneError(t *testing.T) {
	recorder := recordSyncSpans(t)
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*50)
	t.Cleanup(cancel)

	suite := headertest.NewTestSuite(t)
	remoteStore := headertest.NewStore[*headertest.DummyHeader](t, suite, 100)
	ds := dssync.MutexWrap(datastore.NewMapDatastore())
	localStore, err := store.NewStore[*headertest.DummyHeader](ds, store.WithWriteBatchSize(1))
	require.NoError(t, err)
	require.NoError(t, localStore.Start(ctx))
	t.Cleanup(func() { require.NoError(t, localStore.Stop(context.Background())) })

	syncer, err := NewSyncer(
		remoteStore,
		localStore,
		headertest.NewDummySubscriber(),
		WithBlockTime(headertest.HeaderTime),
		WithPruningWindow(time.Nanosecond*50),
	)
	require.NoError(t, err)
	require.NoError(t, syncer.Start(ctx))
	t.Cleanup(func() { require.NoError(t, syncer.Stop(context.Background())) })
	require.Eventually(t, func() bool {
		return localStore.Height() == remoteStore.Height()
	}, time.Second*5, time.Millisecond)

	expectedErr := errors.New("pruning failed")
	var deleteSpan trace.SpanContext
	localStore.OnDelete(func(ctx context.Context, _ uint64) error {
		deleteSpan = trace.SpanContextFromContext(ctx)
		return expectedErr
	})
	require.NoError(t, remoteStore.Append(ctx, suite.NextHeader()))

	_, err = syncer.Head(ctx)
	require.ErrorIs(t, err, expectedErr)

	spans := recorder.Ended()
	pruneSpan := spanByName(t, spans, "prune")
	tailSpan := spanByID(t, spans, pruneSpan.Parent().SpanID())
	headSpan := spanByID(t, spans, tailSpan.Parent().SpanID())
	assert.Equal(t, "head", headSpan.Name())
	assert.Equal(t, "subjective-tail", tailSpan.Name())
	assert.Equal(t, headSpan.SpanContext().SpanID(), tailSpan.Parent().SpanID())
	assert.Equal(t, tailSpan.SpanContext().SpanID(), pruneSpan.Parent().SpanID())
	assert.Equal(t, pruneSpan.SpanContext(), deleteSpan)
	assert.Contains(t, pruneSpan.Attributes(), otelattr.Uint64("from", 1))
	assert.Contains(t, pruneSpan.Attributes(), otelattr.Uint64("to", 51))
	assert.Equal(t, codes.Error, pruneSpan.Status().Code)
	assert.Contains(t, pruneSpan.Status().Description, expectedErr.Error())
}

func TestSyncer_TailReconfiguration(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
	t.Cleanup(cancel)

	suite := headertest.NewTestSuite(t)
	remoteStore := headertest.NewStore[*headertest.DummyHeader](t, suite, 100)

	ds := dssync.MutexWrap(datastore.NewMapDatastore())
	localStore, err := store.NewStore[*headertest.DummyHeader](
		ds,
		store.WithWriteBatchSize(1),
	)
	require.NoError(t, err)
	err = localStore.Start(ctx)
	require.NoError(t, err)

	syncer, err := NewSyncer[*headertest.DummyHeader](
		remoteStore,
		localStore,
		headertest.NewDummySubscriber(),
		WithBlockTime(time.Second*6),
		WithRecencyThreshold(time.Nanosecond),
	)
	require.NoError(t, err)

	err = syncer.Start(ctx)
	require.NoError(t, err)
	time.Sleep(time.Millisecond * 10)
	err = syncer.SyncWait(ctx)
	require.NoError(t, err)
	err = syncer.Stop(ctx)
	require.NoError(t, err)
	time.Sleep(time.Millisecond * 10)

	syncer.Params.SyncFromHeight = 69

	// simulate new head
	err = remoteStore.Append(ctx, suite.NextHeader())
	require.NoError(t, err)

	err = syncer.Start(ctx)
	require.NoError(t, err)

	storeTail, err := localStore.Tail(ctx)
	require.NoError(t, err)
	assert.EqualValues(t, syncer.Params.SyncFromHeight, storeTail.Height())
}

func TestSyncer_TailInitialization(t *testing.T) {
	ctx, cancel := context.WithTimeout(context.Background(), time.Second*5)
	t.Cleanup(cancel)

	suite := headertest.NewTestSuite(t)
	remoteStore := headertest.NewStore[*headertest.DummyHeader](t, suite, 100)

	expectedTail, err := remoteStore.GetByHeight(ctx, 69)
	require.NoError(t, err)

	tests := []struct {
		name                 string
		option               Option
		expected             func() *headertest.DummyHeader
		expectedAfterRestart func() *headertest.DummyHeader
	}{
		{
			"Estimate",
			func(p *Parameters) {}, // noop to trigger estimation,
			func() *headertest.DummyHeader {
				remoteTail, err := remoteStore.Tail(ctx)
				require.NoError(t, err)
				return remoteTail
			},
			func() *headertest.DummyHeader {
				remoteTail, err := remoteStore.Tail(ctx)
				require.NoError(t, err)
				return remoteTail
			},
		},
		{
			"SyncFromHash",
			WithSyncFromHash(expectedTail.Hash().String()),
			func() *headertest.DummyHeader {
				return expectedTail
			},
			func() *headertest.DummyHeader {
				expectedTail, err := remoteStore.GetByHeight(ctx, expectedTail.Height()+10)
				require.NoError(t, err)
				return expectedTail
			},
		},
		{
			"SyncFromHeight",
			WithSyncFromHeight(expectedTail.Height()),
			func() *headertest.DummyHeader {
				return expectedTail
			},
			func() *headertest.DummyHeader {
				expectedTail, err := remoteStore.GetByHeight(ctx, expectedTail.Height()-10)
				require.NoError(t, err)
				return expectedTail
			},
		},
	}

	for _, test := range tests {
		t.Run(test.name, func(t *testing.T) {
			ds := dssync.MutexWrap(datastore.NewMapDatastore())
			localStore, err := store.NewStore[*headertest.DummyHeader](
				ds,
				store.WithWriteBatchSize(1),
			)
			require.NoError(t, err)
			err = localStore.Start(ctx)
			require.NoError(t, err)

			syncer, err := NewSyncer[*headertest.DummyHeader](
				remoteStore,
				localStore,
				headertest.NewDummySubscriber(),
				// make sure the blocktime is set for proper tail estimation
				WithBlockTime(headertest.HeaderTime),
				test.option,
			)
			require.NoError(t, err)

			err = syncer.Start(ctx)
			require.NoError(t, err)
			time.Sleep(time.Millisecond * 100)

			// check that the syncer has the expected tail and head
			expectedTail := test.expected()
			storeTail, err := localStore.Tail(ctx)
			require.NoError(t, err)
			assert.EqualValues(t, expectedTail.Height(), storeTail.Height())
			storeHead, err := localStore.Head(ctx)
			require.NoError(t, err)
			assert.EqualValues(t, remoteStore.Height(), storeHead.Height())

			// restart the Syncer and set a new tail
			err = syncer.Stop(ctx)
			require.NoError(t, err)
			expectedTail = test.expectedAfterRestart()
			params := DefaultParameters()
			syncer.Params = &params
			syncer.Params.SyncFromHeight = expectedTail.Height()
			syncer.Params.SyncFromHash = expectedTail.Hash().String()

			// simulate new head
			err = remoteStore.Append(ctx, suite.NextHeader())
			require.NoError(t, err)
			err = syncer.Start(ctx)
			require.NoError(t, err)

			time.Sleep(time.Millisecond * 10)

			// ensure that the Syncer moved to the new tail after restart
			storeTail, err = localStore.Tail(ctx)
			require.NoError(t, err)
			assert.EqualValues(t, int(expectedTail.Height()), int(storeTail.Height()))
			t.Log(expectedTail.Hash().String())
			t.Log(storeTail.Hash().String())
		})
	}
}

func TestSyncer_FindTailHeight(t *testing.T) {
	const blockTime = 10 * time.Second
	const pruningWindow = 2 * blockTime
	base := time.Unix(0, 0).UTC()

	tests := []struct {
		name       string
		offsets    []time.Duration
		wantHeight uint64
	}{
		{
			// A long early gap makes extrapolation from the old tail overshoot the head.
			name:       "estimates_from_head_after_long_gap",
			offsets:    []time.Duration{0, 50, 60, 70, 80},
			wantHeight: 3,
		},
		{
			// The estimate lands at height 2, but the cutoff lies between heights 3 and 4.
			name:       "advances_to_first_header_after_cutoff",
			offsets:    []time.Duration{0, 9, 18, 29, 39},
			wantHeight: 4,
		},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			ctx := context.Background()
			localStore := headertest.NewStore[*headertest.DummyHeader](t, nil, 0)
			headers := make([]*headertest.DummyHeader, len(tt.offsets))
			for i, offset := range tt.offsets {
				headers[i] = &headertest.DummyHeader{
					HeightI:   uint64(i + 1),
					Timestamp: base.Add(offset * time.Second),
				}
			}
			require.NoError(t, localStore.Append(ctx, headers...))

			syncer, err := NewSyncer(
				localStore,
				localStore,
				headertest.NewDummySubscriber(),
				WithBlockTime(blockTime),
				WithPruningWindow(pruningWindow),
			)
			require.NoError(t, err)

			height, err := syncer.findTailHeight(ctx, headers[0], headers[len(headers)-1])
			require.NoError(t, err)
			require.Equal(t, tt.wantHeight, height)
		})
	}
}
