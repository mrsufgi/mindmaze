# mindmaze

A shared memory for a team that works with AI agents. Each person's agent keeps its own notes. mindmaze lets the team
search all of them, always with who wrote what and when. It is one Go program and one Postgres database, and runs on
your own machine.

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
| `TEAM_NAME`                      | The team's name, read when the database is new. Default `Team`       |
| `MODEL_DIR`                      | The embedding model's files. Set in the image. Unset: words only     |
| `HOST`, `PORT`, `LOG_LEVEL`      | Default `127.0.0.1`, `8787`, `info`                                  |

In the sync service set `TOKEN_VERIFY_URL` to mindmaze's `/internal/verify` and `INTERNAL_PROJECTOR_URL` to its
`/internal/project`. [contract/contract.sh](contract/contract.sh) starts the whole set.

```sh
mindmaze serve
mindmaze invite dana Dana owner   # prints a link that works once, for three days
mindmaze open dana                # shares what dana wrote before sharing was on
mindmaze revoke dana              # ends the access and hides the notes
```

A person joins with `CMEM_PRO_ORIGIN=<PUBLIC_URL> npx claude-mem teambrain join <link>` and chooses which projects to
share. Nothing is shared before that.

## Test it

Go needs a C compiler, for the library that runs the model.

```sh
go test -short ./...                                            # without a database and a model
docker build --target model --output model .                     # downloads the model
MODEL_DIR=$PWD/model TEST_DATABASE_URL=postgres://postgres@localhost/postgres go test ./...
docker build --target contract -t mindmaze-contract . && docker run --rm --network none mindmaze-contract
```

The last one runs the real claude-mem client and sync service against the server.
