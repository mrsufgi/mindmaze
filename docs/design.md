# Design

mindmaze is the server a team's memory clients share notes through. Clients keep their own local memory. mindmaze
stores what they choose to share and answers questions about it, per person.

## Decisions

| Question             | Choice                                                                                    |
| -------------------- | ----------------------------------------------------------------------------------------- |
| Language             | Go: one binary, `net/http`, `pgx`, Viper for settings, Zap for logs                       |
| Storage              | One Postgres. Notes, words, vectors, members and sharing choices are all in it            |
| Search               | Words (BM25 in SQL) and meaning (`pgvector`), merged                                      |
| Model                | One small embedding model, run on the CPU inside the server. No language model, no GPU    |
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

- Each note teammates can read has one vector, made from the first 900 characters of its title and text by
  `bge-small-en-v1.5` (384 numbers, 8-bit model).
- Saving a note never waits for the model. A trigger puts the note in the table `embedding` without a vector, and the
  server fills in what is missing, the latest notes first. New notes, edited notes and the first fill of an old
  database are the same work. An edit waits while the vector of the same note is being made.
- The same trigger takes a note out of `embedding` when it is hidden or moved to a private project. A search looks at
  each person's nearest 1,000 only, so hidden notes must not be among them.
- A note without a vector is still found by its words. Without `MODEL_DIR` the whole search is by words.
- Vectors of two models cannot be compared. After a change of model, run `UPDATE embedding SET vector = NULL` once.

## Search

1. By words: the question's rarest words pick the notes, BM25 scores them.
2. By meaning: one bit per number picks each person's 1,000 notes nearest to the question, the whole vectors put them
   in order. A note below a fixed nearness is left out, so a question nobody wrote about finds nothing.
3. The places in the two lists are added up, so their scores need not be comparable.
4. The answer is grouped by person. Everyone with a good note is in it, and it names who has none.

All of it is one query, `search.sql`. There is no index over the vectors: reading the bits of every note needs no tuning,
and an index that skips notes can miss those of the one person asked about.

Measured on 113 private questions, each written from one note, over about 800,000 notes on 2 processors. The answer
counts when the first ten work sessions in it include the one the note is from. Agent words are the same questions as
the list of words an agent searches with.

| Search             | Questions | Agent words | Median time |
| ------------------ | --------- | ----------- | ----------- |
| By words           | 36%       | 60%         | 0.45 s      |
| By meaning         | 35%       | 65%         | 0.16 s      |
| Both               | 43%       | 62%         | 0.64 s      |

The gain of both over words is +7 points on questions (95% interval 0 to +14) and within the noise on agent words.
Comparing the whole vectors of all notes instead of their bits answers no better.

Naming a member in the question narrows it to their notes. The agent that asks gets better answers when it adds likely
synonyms to the question.

## Teams

Today there is one team. claude-mem's client can already belong to several and chooses the shared projects per team, so
groups inside a company are teams: a member, a sharing choice and a note's visibility each belong to a team.

## Order of work

1. Done: the Go server with everything the claude-mem client needs, and word search.
2. Done: vectors, and the search that merges words and meaning.
3. Filters (`file:`, `since:`, `type:`), opening a full note and what happened around it, a better session brief.
4. Teams inside a company.
5. A plain HTTP and MCP adapter for other memory engines.

## Rules

- Notes are private. No log line, error or test holds the text of a real one.
- A ranking change ships only with a measured gain on a fixed set of questions.
