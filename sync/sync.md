# Header recency

`hdr_sync_recency_request_counter` counts completed network head requests
triggered by a non-recent subjective head. Each shared request counts once.
Initialization and callers joining an existing request are excluded.

The `outcome` attribute compares the result after soft-failure handling with
the subjective height when the request began.

- `advanced` means the returned height was higher, even if its timestamp was stale.
- `no_advance` means the height was equal or lower, or the exchange reported
  `ErrKnownHeader`.
- `error` means the request failed for another reason.

To estimate the fraction of successful checks that found nothing newer, divide
the increase in `no_advance` by the combined increases in `no_advance` and
`advanced` over the same interval. A lagging peer can also cause a check to
find nothing newer.
