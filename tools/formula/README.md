# Nektar file formulas

This archive reconstructs two complete source trees from Nektar commit `7a50b9f6506077187b5453d61c160adfd880b0ff`. Run the following from the root of this branch using Python 3 and new destination directories.

```sh
python3 tools/formula/rebuild.py tools/formula/model.zip ../nektar-reference
python3 tools/formula/rebuild.py tools/formula/model.zip ../nektar-candidate --optimized
```

All 1,108 paths are represented. Go, TypeScript and Svelte sources have shared syntax definitions; the other files use byte sequences. The reader verifies each reconstructed file against its Git blob ID and restores its mode. The reference tree is `d75ae117027acc746cdf7a53f80f06439a4a2ce4`. The candidate tree is `7716dc87ed43bacc7efdfb58f38f315a920c7042`.

The candidate shares the CLI's first-nonblank-text helper across memory, docking and hub configuration. It also simplifies the UTF-8 token length check used for source attribution. Both revisions passed targeted CLI and memory tests, including 7,381 argument lists and 29,643 token cases per revision.

To build either reconstructed tree for Linux/amd64 using Go 1.27.4, change into its directory and run:

```sh
CGO_ENABLED=0 GOOS=linux GOARCH=amd64 go build -buildvcs=false -trimpath -o ../nektar ./cmd/nektar
```
