# Design

mindmaze is the server a team's memory clients share notes through. Clients keep their own local memory. mindmaze
stores what they choose to share and answers questions about it, per person.

## Decisions

| Question             | Choice                                                                                    |
| -------------------- | ----------------------------------------------------------------------------------------- |
| Language             | Go: one binary, `net/http`, `pgx`, Viper for settings, Zap for logs                       |
| Storage              | One Postgres. Notes, words, vectors, members and sharing choices are all in it            |
| Search               | Words (BM25 in SQL) and meaning (`pgvector`), merged                                      |
| Model                | One small embedding model, run on the CPU next to the server. No language model, no GPU   |
| First client         | claude-mem, unchanged. mindmaze answers the calls its team client already makes           |
| Other clients        | An adapter per client. The core does not know which client a note came from               |

Not planned: a separate vector store, a search index of our own, a hosted service.

## Layout

```
cmd/mindmaze/                 serve, invite, open, revoke
internal/config/              settings and the logger
internal/domain/memory/       notes, people, sharing, how an answer reads. No database, no HTTP
internal/gateway/postgres/    pgx, schema.sql, search.sql
internal/gateway/embedding/   text to vector
internal/delivery/claudemem/  the HTTP calls of the claude-mem client
contract/                     the real claude-mem client against the real server
```

Delivery imports domain and gateway, gateway imports domain, domain imports neither. A second client is a second
package under `delivery/`.

## A note

A note has an author, a project, a type, a title, a text, a time, and the session it was written in. It is private
until its author shares the project. Every read goes through the view `feed`, which holds shared notes of active
members only, so a query cannot forget the rule.

## Vectors

- Each note has one vector, made from its title and text by `bge-small-en-v1.5` (384 numbers).
- Saving a note never waits for the model. The note is stored without a vector, and one background worker fills in
  what is missing. New notes, edited notes and the first fill of an old database are the same work.
- The model's name is stored with the vector. Changing the model means filling again, not migrating.
- A note without a vector is still found by its words, and so is every note when the model is down.

## Search

1. Words pick and score notes (`search.sql`).
2. The question's vector picks the nearest notes.
3. The two lists are merged by rank, so their scores need not be comparable.
4. The answer is grouped by person. Everyone with a good note is in it, and it names who has none.

Naming a member in the question narrows it to their notes. The agent that asks gets better answers when it adds likely
synonyms to the question.

## Teams

Today there is one team. claude-mem's client can already belong to several and chooses the shared projects per team, so
groups inside a company are teams: a member, a sharing choice and a note's visibility each belong to a team.

## Order of work

1. The Go server with everything the claude-mem client needs, and word search. The contract test decides when it is done.
2. Vectors: the column, the background worker, the merged search.
3. Filters (`file:`, `since:`, `type:`), opening a full note and what happened around it, a better session brief.
4. Teams inside a company.
5. A plain HTTP and MCP adapter for other memory engines.

## Rules

- Notes are private. No log line, error or test holds the text of a real one.
- A ranking change ships only with a measured gain on a fixed set of questions.
