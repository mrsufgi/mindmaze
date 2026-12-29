# Design

mindmaze is the server a team's memory clients share notes through. Clients keep their own local memory. mindmaze
stores the notes they upload, shows teammates what the author chose to share, and answers questions about it, per person.

## Decisions

| Question             | Choice                                                                                    |
| -------------------- | ----------------------------------------------------------------------------------------- |
| Language             | Go: one binary, `net/http`, `pgx`, Viper for settings, Zap for logs                       |
| Storage              | One Postgres. Notes, words, vectors, pictures, members and sharing choices are all in it  |
| Search               | Words (BM25 in SQL) and meaning (`pgvector`), merged                                      |
| Model                | One small embedding model, run on the CPU inside the server. No language model, no GPU    |
| First client         | claude-mem, unchanged. mindmaze answers the calls its team client already makes           |
| Other clients        | MCP accepts notes from any program                                                       |

Not planned: a separate vector store, a search index of our own, a hosted service.

## Layout

```
cmd/mindmaze/                 serve, invite, open, revoke, login, add, remove
internal/config/              settings and the logger
internal/domain/memory/       notes, people, sharing, how an answer reads. No database, no HTTP
internal/gateway/postgres/    pgx, schema.sql, search.sql
internal/gateway/embedding/   text to vector
internal/delivery/claudemem/  the HTTP calls of the claude-mem client
internal/delivery/mcp/        sending and reading over MCP and redeeming an invite
contract/                     the real claude-mem client against the real server
```

Delivery imports domain and gateway, gateway imports domain, domain imports neither. Programs can send and read notes
through MCP.

## A note

A note has an author, a project, a type, a title, a text, a time, and the session it was written in. It is private
until its author shares the project. Every read goes through the function `feed(teams)`, which holds notes shared with those teams since the share
began. The function leaves out the types `frustration`, `emotional_signal` and `sensitive`, which stay
with their author, also in a shared project and when the model that wrote the type put more around its name. The first
two are about a person's mood, and an answer names the person. The third is what claude-mem marks as not to be passed on.
Other notes about a conversation, such as `overconfidence` and `correction`, are shared.

A subtitle, the facts and the files a note read or changed are kept beside it in the table `detail`: a search reads
whole rows of notes to score them, and wider rows would slow it. The files it read and the ones it changed are one list,
as a question about a file wants both. Notes saved before there was this table have no details until their author's
client uploads them again.

MCP accepts a note with a project and title, and optional sender ID, text, type, files and time.
The sender ID belongs to the authenticated member. Sent notes have document IDs starting with `sent:`,
while synced notes start with `observation:`. A new sync epoch clears only synced notes and work entries.
Sent notes go through the same save, vector and sharing rules. Leaving the last team clears both kinds.

## Pictures

A client uploads each picture once, on its own, before or after the notes that name it. So a note keeps the ids of its
pictures in `detail`, nothing ties the two tables, and an opened note links only the pictures that arrived.

- **Who opens one.** Its owner, and whoever can read a note of the owner's that names it. A note of someone else's that
  names it opens nothing. When the note is taken back, becomes private or is deleted, the link stops working.
- **Links hold no secret.** An agent repeats what it reads, so a signed link would end up in other notes. The proxy says
  who opened it, or a token does.
- **Kept as they come.** The client wants a whole picture and a small copy of at most 256 KB. The server makes no copies
  and gives the same one for both. Of 2,960 pictures of four people, 3 were larger, and are refused.
- **In Postgres.** Those pictures are 130 MB beside 4.8 GB of notes. One database means one backup and no other service
  the server has to reach.
- **After a new epoch** they stay: the log brings the notes back, and the client does not send a picture twice.

## Vectors

- Each note except those of the three private types gets a vector, made from the first 900 characters of its title and text by
  `bge-small-en-v1.5` (384 numbers, 8-bit model).
- Saving a note never waits for the model. A trigger puts the note in the table `embedding` without a vector, and the
  server fills in what is missing, the latest notes first. New notes, edited notes and the first fill of an old
  database are the same work. An edit waits while the vector of the same note is being made.
- The same trigger keeps the project and time of a note in `embedding` and takes it out when its type becomes private.
  A search checks sharing before picking each person's nearest 1,000 notes.
- A note the model cannot read loses its embedding row. A note without a vector is still found
  by its words. Without `MODEL_DIR` the whole search is by words.
- The model runs inside the server. ONNX Runtime reports how it is used to Microsoft unless it is told not to. The
  server tells it, and the contract test fails when a report leaves.
- Vectors of two models cannot be compared. After a change of model, run `UPDATE embedding SET vector = NULL` once.

## Search

1. By words: the question's rarest words pick the notes, BM25 scores them. How rare a word is, is estimated from all notes.
2. By meaning: one bit per number picks each person's 1,000 visible notes nearest to the question, the whole vectors
   put them in order. A note below a fixed nearness is left out, so a question nobody wrote about finds nothing.
3. The places in the two lists are added up, so their scores need not be comparable.
4. Everyone's first good note comes first. Other decisions and bugfixes weigh 1.2 times as much in the final ranking.
   The answer is grouped by person, and names who has no good note.

Without a topic, each person's latest 10,000 matching notes are listed by session. The latest session comes first,
and the sessions take turns until the answer is full. Within a session, decisions and corrections come first,
then features, bugfixes, refactors and changes, then discoveries, then other types, latest first among equals.
A note without a session takes a turn of its own. People take turns as well. A busy session can write many notes
in a few minutes. For four people on real notes, the latest 10 notes came from 1 to 5 sessions and held 0 to 2 decisions
or corrections. Taking turns among sessions gave 10 notes from 10 sessions, with 8 or 9 decisions or corrections.
Words such as "working", "recently" and "status" name no topic by themselves, and of 629 questions agents asked,
none with a topic lost it.

A question can hold filters: `file:`, `since:` and `type:`. The function `feed` in `schema.sql` takes these filters, so the search and the list of the latest notes cannot disagree about them. They apply before
each person's 1,000 notes are picked, or a rare note would never be among them. `file:` matches the end of a path at a
slash, because two people keep one project in different places. The index holds the last part of each path, and only a
question that names a folder compares whole paths. The answer says how the filters were read, so that an agent sees when
one was misread.

`note:` shows one note with all its details and up to five notes that its session wrote before and after it. When that
is longer than the client accepts, the note's own text is cut last.

The search is one query, `search.sql`. There is no index over the vectors: reading the bits of every note needs no
tuning, and an index that skips notes can miss those of the one person asked about.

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

On 330 questions that agents really asked, the first ten notes held 42.8% of the notes they then opened with the
weight for decisions and bugfixes, up from 41.0% (95% interval of the gain +0.3 to +3.4 points).
Showing only one note per session in a search covered more sessions (86% instead of 73%, on 110 questions) and fewer
of the opened notes (30% instead of 38%), so the search keeps multiple notes per session.

These times are for notes that are already in memory. With 850,000 notes and 4 GB, the first question after the notes
have left the memory takes 1 to 2 s.

Naming a member in the question narrows it to their notes. The agent that asks gets better answers when it adds likely
synonyms to the question.

A filter that leaves few notes costs nothing or makes a search faster, and one that leaves many makes it up to three
times slower. The same 2 processors and number of notes, with made-up lists of files, median of four questions each:

| Filter                              | Alone   | With a topic, by words | With a topic, both |
| ----------------------------------- | ------- | ---------------------- | ------------------ |
| None                                |         | 0.4 s                  | 0.5 s              |
| `since:7d` (few of the notes)       | 0.04 s  | 0.2 s                  | 0.3 s              |
| `since:90d` (nearly all)            | 0.23 s  | 0.8 s                  | 1.2 s              |
| `type:decision` (few)               | 0.10 s  | 0.3 s                  | 0.5 s              |
| `type:discovery` (most)             |         | 0.7 s                  | 1.1 s              |
| `file:` in 266 notes                | 0.11 s  | 0.2 s                  | 0.2 s              |
| `file:` in 17,000 notes             | 0.13 s  | 0.3 s                  | 0.5 s              |
| `file:` in 195,000 notes            | 0.28 s  | 0.9 s                  | 1.1 s              |
| One that no note passes             | 0.09 s  | 0.07 s                 | 0.12 s             |

Opening a note takes 5 ms, and 45 ms in a session of tens of thousands of notes.

## The session brief

A session starts with one line for each of the 6 latest sessions every teammate had in the project: its latest decision
or correction, or else its latest change, or else its latest discovery. When the lines do not fit, the oldest one of whoever has the
most goes first, so a busy person does not push the others out. It looks at each teammate's latest 10,000 notes in the
project, which takes 75 ms. A session longer than that can hide older ones and its own early decision.

## Teams

A server holds one company. Its people can form teams, and a note is read by the teams its author shares it with.

```
team        id, name                               the first one is the company: an invite leads into it
member      user_id, display_name, role, token     a person, once, however many teams they are in
membership  team, member                           who is in which team
share       team, member, project, since           what a member shows a team, and from when
```

- **Who reads a note.** A member reads a note when its author shares the note's project with a team both are in, and the
  note was written at `since` or later. Notes of the three private types are never shared. Nothing about this is stored
  with the note: sharing, taking back and leaving a team change a few rows of `share`, however many notes there are.
  Leaving the last team deletes the notes.
- **Taking back.** A project that is shared again starts at that moment, so what was taken back stays private. Sharing
  older notes moves `since` back.
- **Moving a note.** A note is read by whoever reads the project it is in now. Moving it to a private project hides it.
- **One way to read.** Every read names the teams it is for. Notes come from `feed(teams)` and work lists from
  `work_feed(teams)`, so a query cannot forget to ask who is reading. The list of names reads `membership` for the same
  teams. The server takes the teams from who signed in, never from the request alone.
  A request is allowed or refused when it starts.
- **The client.** claude-mem names a team when it shows a board or changes what is shared, and none when an agent
  searches or a session starts. Without a name the answer covers all the teams of whoever asks. A name of a team they
  are not in is answered as if it did not exist. A member of multiple teams must name one when changing sharing,
  backfilling or leaving.
- **Who is in the answer.** Names, the list of projects, the count of seats and "no close match" cover the same teams as
  the notes. A person of the team who shares nothing is not listed as silent, but a question that names them
  finds nothing instead of what others wrote. A first name names everyone who has it.
- **Search.** Each person's nearest 1,000 notes are picked among those the reader may see. So the table of vectors holds
  the project and the time of each note queued for a vector or with one. Notes of the three private types stay out.
- **Commands.** `mindmaze add <team> <user-id>...` puts people in a team and makes it when it is new.
  `mindmaze remove <team> <user-id>` takes one out. A new team sees nothing until its members choose what to share with
  it, in claude-mem with `teambrain share --team <id>`.

## Order of work

1. Done: the Go server with everything the claude-mem client needs, and word search.
2. Done: vectors, and the search that merges words and meaning.
3. Done: filters (`file:`, `since:`, `type:`), opening a full note and what happened around it, a better session brief.
4. Done: teams inside a company.
5. Done: reading over MCP.
6. Done: sending notes from another engine.
7. Done: pictures.

## Rules

- Notes are private. No log line, error or test holds the text of a real one.
- A ranking change ships only with a measured gain on a fixed set of questions.
