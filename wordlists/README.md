# Wordlists

Curated subset of [SecLists](https://github.com/danielmiessler/SecLists) (MIT), baked
into the image at `/opt/wordlists` and linked to the conventional `/usr/share/wordlists`
so ffuf, gobuster, feroxbuster, hydra, john, sqlmap and anything else that expects a
wordlist directory finds one without a network fetch at scan time.

The full SecLists tree is about 1 GB; this is the web-recon and small-credential slice
(about 2.5 MB). Add files here and rebuild, or drop them into a running container with
`podman cp` if you need a one-off list.

| File | Lines | Use |
|---|---|---|
| `raft-small-words.txt` | 43 007 | general path/parameter brute force |
| `raft-small-directories.txt` | 20 115 | fast directory discovery |
| `raft-medium-directories.txt` | 29 999 | deeper directory discovery |
| `common.txt` | 4 751 | quick first-pass directories |
| `quickhits.txt` | 2 571 | high-signal paths (`.git`, backups, admin) |
| `api-endpoints.txt` | 295 | API route discovery |
| `burp-parameter-names.txt` | 6 453 | parameter name fuzzing |
| `subdomains-top1million-5000.txt` | 5 000 | subdomain enumeration |
| `namelist.txt` | 151 265 | DNS brute force |
| `10k-most-common.txt` | 10 001 | password guessing |
| `top-usernames-shortlist.txt` | 17 | username guessing |

Refreshed from `master` on 2026-11-29. Pinning happens at the Docker build (the files
are committed), so a rebuild never reaches github.com for them.
