Vendored go-www/silverlining v1.3.3 with two changes, so the benchmark answers
with a valid HTTP-date and a server name that identifies it:

- `h1/fastdate.go`: format `Date` with `http.TimeFormat` (GMT); upstream uses
  `time.RFC1123` on a UTC time, which prints `UTC` and is not a valid HTTP-date.
- `h1/response.go`: `Server: silverlining` instead of `Server: h1`.

Tests, examples, and fuzz targets are removed.
