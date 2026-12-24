# mindmaze

A shared memory for teams in one company that work with AI agents. Each person's agent keeps its own notes. mindmaze
lets teammates search the notes they share, always with who wrote what and when. It is one Go program and one Postgres
database, and runs on your own machine.

The first client is [claude-mem](https://github.com/thedotmack/claude-mem), unchanged. [docs/design.md](docs/design.md)
says how it works and what comes next.

## Run it

You need Postgres 18 with [pgvector](https://github.com/pgvector/pgvector), where a superuser has run `CREATE EXTENSION
vector` in mindmaze's database, and claude-mem's own sync service (`services/sync-api` in its repository), which receives
each person's notes and passes them on. Put both servers behind one HTTPS address: `/v1` goes to the sync service, `/api`
and `/healthz` go to mindmaze. Never expose `/internal`.

The image is for x86-64. On another processor, empty `MODEL_DIR` to search by words only.

| Setting                          | Meaning                                                              |
| -------------------------------- | -------------------------------------------------------------------- |
| `DATABASE_URL`                   | The database. mindmaze creates its tables when it starts             |
| `PUBLIC_URL`                     | The address clients use                                              |
| `CMEM_INTERNAL_PROJECTOR_SECRET` | The same long random text as in the sync service                     |
| `TEAM_NAME`                      | The company's name, read when the database is new. Default `Team`    |
| `MODEL_DIR`                      | The embedding model's files. Set in the image. Unset: words only     |
| `HOST`, `PORT`, `LOG_LEVEL`      | Default `127.0.0.1`, `8787`, `info`                                  |

In the sync service set `TOKEN_VERIFY_URL` to mindmaze's `/internal/verify` and `INTERNAL_PROJECTOR_URL` to its
`/internal/project`. [contract/contract.sh](contract/contract.sh) starts the whole set.

```sh
mindmaze serve
mindmaze invite dana Dana owner   # prints a link that works once, for three days
mindmaze add pottery dana         # creates a team and adds an invited member
mindmaze remove pottery dana      # takes dana out of pottery, keeping the notes
mindmaze open dana                # opens older notes for the company
mindmaze open dana pottery        # opens older notes for pottery
mindmaze revoke dana              # ends the access and hides the notes
```

A person joins with `CMEM_PRO_ORIGIN=<PUBLIC_URL> npx claude-mem teambrain join <link>` and chooses which projects to
share with each team. An invite leads into the company. Use `teambrain share --team <id>` to share with another team.
An agent searches all of its teams, and boards and memories can name one team. Nothing is shared before the author
chooses. Notes of the types `frustration`, `emotional_signal` and `sensitive` are never shown to others.

## Ask it

An agent asks with the client's tool `team_search`. A question is plain words, and these words narrow it:

| In the question                           | Finds                                                                |
| ----------------------------------------- | -------------------------------------------------------------------- |
| `Dana`                                    | Notes of that person                                                 |
| `file:share.go`, `file:postgres/share.go` | Notes that read or changed the file, in anyone's copy of the project |
| `since:24h`, `since:7d`, `since:2w`       | Notes written since then                                             |
| `since:2026-12-01`                        | Notes written since midnight UTC of that day                         |
| `type:decision`                           | Notes of that type                                                   |
| `note:123`, or only `#123`                | The whole note, its files, and what its session wrote around it      |

They combine: `Dana type:decision since:2w cache`. Of several people, files or types one is enough. Without other words
the answer is the latest notes that match. The answer says how the filters were read. A word that only looks like a
filter, such as a URL, is searched for like any other.

## Test it

Go needs a C compiler, for the library that runs the model.

```sh
go test -short ./...                                            # without a database and a model
docker build --target model --output model .                     # downloads the model
MODEL_DIR=$PWD/model TEST_DATABASE_URL=postgres://postgres@localhost/postgres go test ./...
docker build --target contract -t mindmaze-contract . && docker run --rm --network none mindmaze-contract
```

The last one runs the real claude-mem client and sync service against the server.
