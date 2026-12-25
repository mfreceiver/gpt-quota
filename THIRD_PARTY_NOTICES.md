# Third-Party Notices

`gpt-quota` is licensed under the Apache License, Version 2.0 (see [LICENSE](LICENSE)).
It is built on third-party components that keep their own licenses. This file lists
every such component that can reach a `gpt-quota` build, with the exact version pinned
in [`go.mod`](go.mod) and the copyright notices shipped by each project.

Nothing in this file modifies the licenses below; it only reproduces and points at
them. The full license files are available locally after `go mod download` under
`$(go env GOMODCACHE)/<module>@<version>/` (usually named `LICENSE`).

## 1. Compiled into the default binary

The table below is what `CGO_ENABLED=0 go build` for linux/amd64 actually links, as
reported by `go version -m ./gptquota`, plus non-Go code that was translated to Go and
committed inside those modules. "Packages used" lists the packages of the module that
are compiled; parts of a module that are not listed are **not** in the binary.

| Component | Version | License | Copyright notice(s) | Packages used |
| --- | --- | --- | --- | --- |
| Go standard library and runtime | go1.26 (module requires `go 1.26.0`) | BSD-3-Clause | `Copyright (c) 2009 The Go Authors. All rights reserved.` | — |
| `github.com/klauspost/compress` | v1.20.5 | BSD-3-Clause | `Copyright (c) 2012 The Go Authors. All rights reserved.`<br>`Copyright (c) 2019 Klaus Post. All rights reserved.`<br>For `internal/snapref`: `Copyright (c) 2011 The Snappy-Go Authors. All rights reserved.` | `zstd`, `fse`, `huff0`, `zstd/internal/xxhash`, `internal/cpuinfo`, `internal/le`, `internal/regmask`, `internal/snapref` |
| `modernc.org/sqlite` | v1.61.0 | BSD-3-Clause | `Copyright (c) 2017 The Sqlite Authors. All rights reserved.` | `sqlite`, `lib`, `vtab` |
| SQLite (C library translated to Go, bundled in `modernc.org/sqlite/lib`) | 3.54.1 | Public domain | See [SQLite's copyright notice](https://www.sqlite.org/copyright.html), reproduced in §4 | — |
| `modernc.org/libc` | v1.79.0 | BSD-3-Clause | `Copyright (c) 2017 The Libc Authors. All rights reserved.` | `libc`, `libc/uuid/uuid`, `libc/sys/types` |
| musl libc (C library translated to Go, bundled in `modernc.org/libc`) | — | MIT | `Copyright © 2005-2020 Rich Felker, et al.` — musl also carries per-file notices (TRE regex © 2001-2008 Ville Laurikari; parts © Sun Microsystems, David Schultz, Steven G. Kargl, Bruce D. Evans, Stephen L. Moshier, Arm Limited, David Burren, Valentin Ochs) under MIT-compatible terms; see the module's `LICENSE-3RD-PARTY.md` | — |
| `modernc.org/mathutil` | v1.7.1 | BSD-3-Clause | `Copyright (c) 2014 The mathutil Authors. All rights reserved.` | `mathutil` |
| `modernc.org/memory` | v1.12.1 | BSD-3-Clause | `Copyright (c) 2017 The Memory Authors. All rights reserved.`<br>Also carries `LICENSE-GO` (`Copyright (c) 2009 The Go Authors. All rights reserved.`, BSD-3-Clause) and `LICENSE-MMAP-GO` (`Copyright (c) 2011, Evan Shaw <edsrzf@gmail.com>`, BSD-3-Clause) | `memory` |
| `golang.org/x/sys` | v0.49.0 | BSD-3-Clause | `Copyright 2009 The Go Authors.` | `unix` |
| `github.com/dustin/go-humanize` | v1.1.0 | MIT | `Copyright (c) 2005-2008  Dustin Sallings <dustin@spy.net>` | `go-humanize` |
| `github.com/google/uuid` | v1.6.0 | BSD-3-Clause | `Copyright (c) 2009,2014 Google Inc. All rights reserved.` | `uuid` |
| `github.com/remyoudompheng/bigfft` | v0.0.0-20230129092748-24d4a6f8daec | BSD-3-Clause | `Copyright (c) 2012 The Go Authors. All rights reserved.` | `bigfft` |

Notes:

- `github.com/klauspost/compress` ships one `LICENSE` with several sections scoped by
  directory. Only the BSD-3-Clause sections apply to the packages compiled here. The
  Apache-2.0 section (`gzhttp/*`, Copyright 2016-2017 The New York Times Company) and
  the MIT sections (`s2/cmd/internal/readahead/*`, `s2/cmd/internal/filepathx/*`) cover
  packages that `gpt-quota` does **not** import.
- `modernc.org/sqlite` is a BSD-3-Clause Go driver. **Only the embedded SQLite C code
  is public domain**; the driver and its sibling `modernc.org/*` modules are
  BSD-3-Clause and keep their copyright notices.
- The optional vector-search extension `modernc.org/sqlite/vec` (sqlite-vec v0.1.9,
  MIT, `Copyright (c) 2024 Alex Garcia`) is **not** imported by `gpt-quota` and is not
  part of the binary.

## 2. Declared in `go.mod` but not compiled into the default binary

These modules are listed as `// indirect` in `go.mod` (they are required by
`modernc.org/libc` for platforms that this build does not target). They are downloaded
by `go mod download` but no package from them is compiled into the default binary.

| Component | Version | License | Copyright notice(s) |
| --- | --- | --- | --- |
| `github.com/mattn/go-isatty` | v0.0.24 | MIT | `Copyright (c) Yasuhiro MATSUMOTO <mattn.jp@gmail.com>` |
| `github.com/ncruces/go-strftime` | v1.1.0 | MIT | `Copyright (c) 2022 Nuno Cruces` |

## 3. Present in the module graph only

`go list -m all` also resolves the modules below. They are build, test or code-generation
dependencies of the dependencies above; none of their packages is compiled into a
`gpt-quota` binary and none is vendored in this repository.

| Component | Version | License |
| --- | --- | --- |
| `github.com/google/pprof` | v0.0.0-20261016150608-1facf8f91b50 | Apache-2.0 |
| `github.com/hashicorp/golang-lru/v2` | v2.0.7 | MPL-2.0 |
| `golang.org/x/mod` | v0.42.0 | BSD-3-Clause |
| `golang.org/x/sync` | v0.24.0 | BSD-3-Clause |
| `golang.org/x/tools` | v0.52.0 | BSD-3-Clause |
| `modernc.org/cc/v4` | v4.30.3 | BSD-3-Clause |
| `modernc.org/ccgo/v4` | v4.37.0 | BSD-3-Clause |
| `modernc.org/fileutil` | v1.4.0 | BSD-3-Clause |
| `modernc.org/gc/v2` | v2.6.5 | BSD-3-Clause |
| `modernc.org/gc/v3` | v3.2.0 | BSD-3-Clause |
| `modernc.org/goabi0` | v0.2.0 | BSD-3-Clause |
| `modernc.org/opt` | v0.2.0 | BSD-3-Clause |
| `modernc.org/sortutil` | v1.2.1 | BSD-3-Clause |
| `modernc.org/strutil` | v1.2.1 | BSD-3-Clause |
| `modernc.org/token` | v1.1.0 | BSD-3-Clause |

## 4. License texts

### BSD-3-Clause

Applies to the Go standard library, `github.com/klauspost/compress`, the
`modernc.org/*` modules, `golang.org/x/sys`, `github.com/google/uuid` and
`github.com/remyoudompheng/bigfft`. Each project substitutes its own copyright line,
listed in the tables above.

```
Copyright <year> <copyright holder>. All rights reserved.

Redistribution and use in source and binary forms, with or without
modification, are permitted provided that the following conditions are
met:

   * Redistributions of source code must retain the above copyright
notice, this list of conditions and the following disclaimer.
   * Redistributions in binary form must reproduce the above copyright
notice, this list of conditions and the following disclaimer in the
documentation and/or other materials provided with the distribution.
   * Neither the name of the copyright holder nor the names of its
contributors may be used to endorse or promote products derived from
this software without specific prior written permission.

THIS SOFTWARE IS PROVIDED BY THE COPYRIGHT HOLDERS AND CONTRIBUTORS
"AS IS" AND ANY EXPRESS OR IMPLIED WARRANTIES, INCLUDING, BUT NOT
LIMITED TO, THE IMPLIED WARRANTIES OF MERCHANTABILITY AND FITNESS FOR
A PARTICULAR PURPOSE ARE DISCLAIMED. IN NO EVENT SHALL THE COPYRIGHT
OWNER OR CONTRIBUTORS BE LIABLE FOR ANY DIRECT, INDIRECT, INCIDENTAL,
SPECIAL, EXEMPLARY, OR CONSEQUENTIAL DAMAGES (INCLUDING, BUT NOT
LIMITED TO, PROCUREMENT OF SUBSTITUTE GOODS OR SERVICES; LOSS OF USE,
DATA, OR PROFITS; OR BUSINESS INTERRUPTION) HOWEVER CAUSED AND ON ANY
THEORY OF LIABILITY, WHETHER IN CONTRACT, STRICT LIABILITY, OR TORT
(INCLUDING NEGLIGENCE OR OTHERWISE) ARISING IN ANY WAY OUT OF THE USE
OF THIS SOFTWARE, EVEN IF ADVISED OF THE POSSIBILITY OF SUCH DAMAGE.
```

### MIT

Applies to `github.com/dustin/go-humanize`, `github.com/mattn/go-isatty`,
`github.com/ncruces/go-strftime` and the musl libc code translated inside
`modernc.org/libc`. Each project substitutes its own copyright line, listed in the
tables above.

```
Permission is hereby granted, free of charge, to any person obtaining a copy
of this software and associated documentation files (the "Software"), to deal
in the Software without restriction, including without limitation the rights
to use, copy, modify, merge, publish, distribute, sublicense, and/or sell
copies of the Software, and to permit persons to whom the Software is
furnished to do so, subject to the following conditions:

The above copyright notice and this permission notice shall be included in all
copies or substantial portions of the Software.

THE SOFTWARE IS PROVIDED "AS IS", WITHOUT WARRANTY OF ANY KIND, EXPRESS OR
IMPLIED, INCLUDING BUT NOT LIMITED TO THE WARRANTIES OF MERCHANTABILITY,
FITNESS FOR A PARTICULAR PURPOSE AND NONINFRINGEMENT. IN NO EVENT SHALL THE
AUTHORS OR COPYRIGHT HOLDERS BE LIABLE FOR ANY CLAIM, DAMAGES OR OTHER
LIABILITY, WHETHER IN AN ACTION OF CONTRACT, TORT OR OTHERWISE, ARISING FROM,
OUT OF OR IN CONNECTION WITH THE SOFTWARE OR THE USE OR OTHER DEALINGS IN THE
SOFTWARE.
```

### SQLite — public domain

Reproduced from `modernc.org/sqlite` (`LICENSE-SQLITE`), which carries SQLite's own
notice:

> SQLite Is Public Domain
>
> All of the code and documentation in SQLite has been dedicated to the public
> domain by the authors. All code authors, and representatives of the companies
> they work for, have signed affidavits dedicating their contributions to the
> public domain and originals of those signed affidavits are stored in a firesafe
> at the main offices of Hwaci. Anyone is free to copy, modify, publish, use,
> compile, sell, or distribute the original SQLite code, either in source code
> form or as a compiled binary, for any purpose, commercial or non-commercial,
> and by any means.

This dedication covers the SQLite library code itself only. It does **not** extend to
the `modernc.org/sqlite` driver (BSD-3-Clause) or to any other `modernc.org/*` module.

### Apache-2.0 and MPL-2.0

The Apache License 2.0 text is reproduced in [LICENSE](LICENSE). The Mozilla Public
License 2.0 text is available at <https://mozilla.org/MPL/2.0/>.

## 5. Keeping this file current

After changing dependencies, re-check the tables with:

```sh
go list -m all                     # resolved module graph
go version -m ./gptquota           # modules actually linked into a built binary
go list -deps ./... | grep -v '^github.com/mfreceiver/gpt-quota' | cut -d/ -f1-3 | sort -u
```
