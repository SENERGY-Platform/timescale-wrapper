<a href="https://github.com/SENERGY-Platform/timescale-wrapper/actions/workflows/tests.yml" rel="nofollow">
    <img src="https://github.com/SENERGY-Platform/timescale-wrapper/actions/workflows/tests.yml/badge.svg" alt="Tests" />
</a>

## Continuous aggregates

A grouped query (`groupTime`) reads a continuous aggregate (CA) instead of the device table when the
CA's `view_definition` aggregates every requested column with the requested function
(`pkg/tablenames`, `ContinuousAggregateQuery`).

Element filters are applied to the rows of the CA, so they must not change what the CA already
aggregated. A CA is therefore used for an element with filters only if the CA carries the same filter
per column (`last(c, "time") FILTER (WHERE (...)) AS c`), and an unfiltered CA is never used for such an
element. All of these must hold, otherwise the device table is read:

- no filter has `math`
- all filters are on one column `C`, and `C` is the only requested column
- the filters are either `!= 0` (optionally with `!= null`), which needs
  `<fn>(C, "time") FILTER (WHERE (C <> (0)::<type>)) AS C`, or only `!= null`, which needs
  `<fn>(C, "time") FILTER (WHERE (C IS NOT NULL)) AS C`. `min`, `max` and `sum` have no `"time"` argument.

The filters stay in the `WHERE` clause on the CA's rows. Buckets whose filtered value is NULL drop out,
and `difference-*` aggregations take the difference between the remaining buckets.
