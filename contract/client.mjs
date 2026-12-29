/**
 * Two people use the real claude-mem client against this server and the real sync service, behind one address
 * as a reverse proxy gives them. Runs inside the `contract` image (contract.sh).
 */
import { createHash, randomBytes } from 'node:crypto';
import { appendFileSync, mkdirSync, mkdtempSync, writeFileSync } from 'node:fs';
import { tmpdir } from 'node:os';
import { join } from 'node:path';

const { $ } = Bun;
const SRC = '/opt/contract/claude-mem/src';
const { SessionStore } = await import(`${SRC}/services/sqlite/SessionStore.ts`);
const { CloudSync } = await import(`${SRC}/services/sync/CloudSync.ts`);
const { SyncApply } = await import(`${SRC}/services/sync/SyncApply.ts`);
const { SyncClient } = await import(`${SRC}/services/sync/SyncClient.ts`);
const { emitRemapProject } = await import(`${SRC}/services/sync/remap-outbox.ts`);
const { MediaCloudClient, MediaCloudReplicaResolver, MediaCloudSync } = await import(
	`${SRC}/services/media/cloud.ts`
);
const { MediaStore } = await import(`${SRC}/services/media/store.ts`);
const tb = await import(`${SRC}/shared/teambrain.ts`);
const install = await import(`${SRC}/npx-cli/commands/install.ts`);

const ORIGIN = process.env.CMEM_PRO_ORIGIN;
/** The server under test, a path or a name, and its database. */
const SERVER = process.env.MINDMAZE;
const DATABASE = process.env.MINDMAZE_DATABASE;
const T = 15_000;
let failed = 0;
const check = (ok, name, detail) => {
	if (!ok) failed++;
	console.log(
		`${ok ? 'PASS' : 'FAIL'}  ${name}${ok || detail === undefined ? '' : ` :: ${JSON.stringify(detail).slice(0, 600)}`}`,
	);
};
const run = async (...args) => (await $`${SERVER} ${args}`.text()).trim();
// ONNX Runtime reports to its maker unless it is told not to. In here that address is this listener.
let reports = 0;
appendFileSync('/etc/hosts', '127.0.0.1 mobile.events.data.microsoft.com\n');
const maker = Bun.listen({
	hostname: '127.0.0.1',
	port: 443,
	socket: {
		open() {
			reports++;
		},
		data() {},
	},
});
const must = (r) => {
	if (!r.ok) throw new Error(`client refused: ${JSON.stringify(r)}`);
	return r.value;
};

async function joinTeam(link) {
	const pairing = await install.startInstallerOAuthPairing({
		source: 'teambrain_join',
		teamInvite: new URL(link).hash.slice('#invite='.length),
	});
	if (!pairing) return null;
	return install.waitForInstallerPairing(pairing, 'teambrain_join', 'test');
}

function openDevice(name, ready) {
	const dir = mkdtempSync(join(tmpdir(), `mindmaze-${name}-`));
	const store = new SessionStore(join(dir, 'claude-mem.db'));
	const deviceId = crypto.randomUUID();
	const cloud = new CloudSync(
		store.db,
		{
			CLAUDE_MEM_CLOUD_SYNC_DEVICE_ID: deviceId,
			CLAUDE_MEM_CLOUD_SYNC_DEVICE_NAME: name,
			CLAUDE_MEM_CLOUD_SYNC_HUB_URL: ready.hubUrl,
			CLAUDE_MEM_CLOUD_SYNC_TOKEN: ready.setupToken,
			CLAUDE_MEM_CLOUD_SYNC_USER_ID: ready.userId,
			CLAUDE_MEM_WORK_VIEW_SHARED_STATE: 'true',
		},
		{ debounceMs: 50, requestTimeoutMs: 20_000, settingsPath: join(dir, 'settings.json') },
	);
	const apply = new SyncApply(store.db, { deviceId });
	const client = new SyncClient(apply, {
		activePollMs: 60_000,
		deviceId,
		deviceName: name,
		hubUrl: ready.hubUrl,
		idlePollMs: 60_000,
		minPullGapMs: 0,
		requestTimeoutMs: 20_000,
		suspendAfterMs: 600_000,
		token: ready.setupToken,
		userId: ready.userId,
		wsEnabled: false,
	});
	const connection = {
		syncToken: ready.setupToken,
		syncUserId: ready.userId,
		teambrainUrl: ready.teambrainUrl,
		teamId: ready.team.id,
	};
	const observe = (memory, project, title, narrative, more) =>
		store.storeObservation(
			memory,
			project,
			{
				concepts: [],
				facts: ['a fact'],
				files_modified: [],
				files_read: [],
				narrative,
				subtitle: null,
				title,
				type: 'discovery',
				...more,
			},
			1,
			0,
		).id;
	const note = (project, title, narrative, more) => {
		const content = `content-${crypto.randomUUID()}`,
			memory = `memory-${crypto.randomUUID()}`;
		const id = store.createSDKSession(
			content,
			project,
			`PROMPT_SECRET ${title}`,
			undefined,
			'claude',
		);
		store.updateMemorySessionId(id, memory);
		store.saveUserPrompt(content, 1, `PROMPT_SECRET ${title}`, id);
		store.storeSummary(memory, project, {
			completed: '',
			investigated: '',
			learned: '',
			next_steps: '',
			notes: null,
			request: `SUMMARY_SECRET ${title}`,
		});
		return observe(memory, project, title, narrative, more);
	};
	const push = async () => {
		const end = Date.now() + 40_000;
		for (;;) {
			await cloud.flush();
			const left = Object.values(cloud.status().pending).reduce((a, b) => a + b, 0);
			if (left === 0) return;
			if (Date.now() > end) throw new Error(`push stuck: ${JSON.stringify(cloud.status())}`);
			await Bun.sleep(100);
		}
	};
	const queueDelete = (id) =>
		cloud.queueDelete('observation', String(id), new Date().toISOString());
	return {
		client,
		close: () => {
			cloud.stop();
			client.stop();
			store.db.close();
		},
		connection,
		media: new MediaStore(store.db, dir),
		note,
		observe,
		push,
		queueDelete,
		store,
	};
}

const psql = async (database, query) =>
	(await $`runuser -u postgres -- psql -XAtd ${database} -c ${query}`.text()).trim();
const teamDb = (query) => psql(DATABASE, query);

const projectorSecret = process.env.CMEM_INTERNAL_PROJECTOR_SECRET;
/** Sends one page of notes as the sync service does. */
const sendPage = (user, ops) =>
	fetch('http://127.0.0.1:8787/internal/project', {
		body: JSON.stringify({
			epoch: '1',
			from_seq_exclusive: '0',
			ops,
			through_seq: String(ops.length),
			user_id: user,
		}),
		headers: { Authorization: `Bearer ${projectorSecret}` },
		method: 'POST',
	});
const noteOp = (seq, id, payload) => ({
	body: JSON.stringify({
		id,
		kind: 'observation',
		payload: payload && { created_at_epoch: '1', project: 'p', title: 'a title', ...payload },
	}),
	seq: String(seq),
});

const adaLink = await run('invite', 'ada', 'Ada', 'owner');
const graceLink = await run('invite', 'grace', 'Grace');
const adaReady = await joinTeam(adaLink);
const graceReady = await joinTeam(graceLink);
check(
	adaReady?.kind === 'ready' && graceReady?.kind === 'ready',
	'both people join with an invite link',
	{ adaReady, graceReady },
);
check((await joinTeam(adaLink)) === null, 'a used invite is refused');
const earlierLink = await run('invite', 'grace', 'Grace');
const unusedLink = await run('invite', 'grace', 'Grace');
check((await joinTeam(earlierLink)) === null, 'a new invite replaces the unused one');

const ada = openDevice('ada', adaReady),
	grace = openDevice('grace', graceReady);
const { teamId } = ada.connection;
const visible = async (who, selectedTeam = teamId) => {
	const page = must(
		await tb.fetchTeamBrainMemories(
			who.connection,
			new URLSearchParams({ team_id: selectedTeam }),
			T,
			true,
		),
	);
	return page.memories;
};

const mine = must(await tb.fetchTeamBrainStatus(ada.connection, T, true));
check(
	mine.length === 1 && mine[0].broadcasting === false && mine[0].role === 'owner',
	'joining shares nothing',
	mine,
);

ada.note('webapp', 'BEFORE_SHARING note', 'written before sharing was on');
await ada.push();
must(
	await tb.updateTeamBrainMembership(
		ada.connection,
		{ broadcasting: true, projects: ['webapp'], teamId },
		T,
	),
);
check((await visible(grace)).length === 0, 'notes written before sharing stay private');

await Bun.sleep(20);
const cacheNote = ada.note(
	'webapp/fix-labels',
	'Shelf labels drop the glaze name',
	'The label left out the glaze name, so two bowls shared one shelf.',
);
ada.note('side-project', 'PRIVATE_PROJECT note', 'nobody else should read this');
ada.store.appendWorkStateEntry({
	fields: { status: 'doing', task: 'Add the glaze name' },
	listName: 'label-fix',
	project: 'webapp',
});
ada.store.appendWorkStateEntry({
	fields: { status: 'dropped', task: 'Old idea' },
	listName: 'label-fix',
	project: 'webapp',
});
ada.store.appendWorkStateEntry({
	fields: { status: 'todo', task: 'PRIVATE_TASK' },
	listName: 'private-list',
	project: 'side-project',
});
await ada.push();

const seen = await visible(grace);
check(
	seen.length === 1 && seen[0].author === 'Ada' && seen[0].title.startsWith('Shelf labels'),
	'Grace sees the shared note with its author',
	seen,
);

const brief = must(
	await tb.fetchTeamBrief(grace.connection, 'webapp/another-branch', T, teamId, true),
);
check(
	brief.text.includes('Ada') && brief.text.includes('Shelf labels drop'),
	'session brief carries it, across worktrees',
	brief,
);
console.log('----- what an agent sees\n' + tb.formatTeamBrief(brief) + '\n-----');
check(
	must(await tb.fetchTeamBrief(ada.connection, 'webapp', T, teamId, true)).text === '',
	'your own notes are not repeated in your brief',
);

const found = must(
	await tb.searchTeamBrain(grace.connection, 'why do two bowls have the same label?', 5, T),
);
check(
	found.text.includes('Shelf labels drop') && found.text.includes('Ada'),
	'team_search answers a question',
	found,
);
const searchText = async (query) =>
	must(await tb.searchTeamBrain(grace.connection, query, 5, T)).text;
check(
	(await searchText("Ada's shelf labels")).includes('Shelf labels drop') &&
		(await searchText('what did ada do')).includes('Shelf labels drop') &&
		!(await searchText('Grace shelf labels')).includes('Shelf labels drop'),
	'naming a person in a search returns only their notes',
);
const one = must(
	await tb.fetchTeamBrainMemories(
		grace.connection,
		new URLSearchParams({ id: seen[0].id, team_id: teamId }),
		T,
		true,
	),
);
check(one.narrative?.includes('left out the glaze name'), 'the full note opens by id');

const board = must(await tb.fetchTeamBrainBoard(grace.connection, teamId, T, true));
check(
	board.lists.length === 1 &&
		board.lists[0].display_name === 'Ada' &&
		board.lists[0].tasks.length === 1 &&
		board.lists[0].closed_task_count === 1,
	'the board shows the shared list only',
	board,
);

const everything = JSON.stringify([
	seen,
	brief,
	found,
	one,
	board,
	must(
		await tb.searchTeamBrain(
			grace.connection,
			'PRIVATE_PROJECT PROMPT_SECRET SUMMARY_SECRET PRIVATE_TASK BEFORE_SHARING nobody read',
			50,
			T,
		),
	),
]);
check(
	!/PRIVATE_PROJECT|PRIVATE_TASK|PROMPT_SECRET|SUMMARY_SECRET|BEFORE_SHARING/.test(everything),
	'private project, prompts, summaries and old notes never appear',
);
const holding = (table, marker) =>
	`SELECT count(*) FROM ${table} t WHERE t::text ILIKE '%${marker}%'`;
for (const marker of ['PROMPT_SECRET', 'SUMMARY_SECRET']) {
	const uploaded = await psql('sync-api', holding('sync_ops', marker));
	const kept = [
		await teamDb(holding('observation', marker)),
		await teamDb(holding('work_entry', marker)),
		await teamDb(holding('detail', marker)),
	];
	check(
		uploaded !== '0' && kept.every((n) => n === '0'),
		`${marker}: uploaded, and never in the team database`,
		{ kept, uploaded },
	);
}

await grace.client.pullOnce({ force: true, timeoutMs: 20_000 });
const pulled = grace.client.status();
check(
	pulled.lastSuccessAt !== null && pulled.lastError === null,
	"  control: Grace's client did pull",
	pulled,
);
const leaked =
	grace.store.db.prepare('SELECT count(*) AS n FROM observations').get().n +
	grace.store.db.prepare('SELECT count(*) AS n FROM user_prompts').get().n;
check(leaked === 0, "Ada's memory is not copied into Grace's database", leaked);

const adaLog = (token) =>
	fetch(`${ORIGIN}/v1/sync/changes?since=0`, {
		headers: { Authorization: `Bearer ${token}`, 'X-Device-Id': 'x', 'X-User-Id': 'ada' },
	});
const cross = await adaLog(grace.connection.syncToken);
check([401, 403].includes(cross.status), "Grace's token cannot read Ada's sync log", cross.status);
const own = await adaLog(ada.connection.syncToken);
check(own.status === 200, '  control: Ada can read their own', own.status);
const bad = await tb.fetchTeamBrainStatus({ ...grace.connection, syncToken: 'wrong' }, T);
check(!bad.ok && bad.kind === 'refused', 'a wrong token is refused', bad);
const otherTeam = await tb.fetchTeamBrainBoard(grace.connection, crypto.randomUUID(), T, true);
check(!otherTeam.ok && otherTeam.kind === 'not_a_member', 'another team id is refused', otherTeam);

const filled = must(await tb.backfillTeamBrain(ada.connection, { days: 30, teamId }, 30_000));
const after = (await visible(grace)).map((m) => m.title);
check(
	filled.copied === 1 &&
		after.includes('BEFORE_SHARING note') &&
		!after.some((t) => t.includes('PRIVATE_PROJECT')),
	'backfill adds older notes from shared projects only',
	{ after, filled },
);

const moved = ada.note('webapp', 'Moved to a private project', 'started in webapp');
await ada.push();
const wasShared = (await visible(grace)).some((m) => m.title === 'Moved to a private project');
const session = ada.store.db
	.prepare('SELECT memory_session_id AS m FROM observations WHERE id = ?')
	.get(moved).m;
emitRemapProject(ada.store.db, { memory_session_id: session }, { project: 'side-project' });
await ada.push();
check(
	wasShared && !(await visible(grace)).some((m) => m.title === 'Moved to a private project'),
	'moving a note to a private project hides it',
);
const share = (projects) =>
	tb.updateTeamBrainMembership(ada.connection, { broadcasting: true, projects, teamId }, T);
must(await share(['webapp', 'side-project']));
check(
	!(await visible(grace)).some((m) => m.title === 'Moved to a private project'),
	'and sharing that project later does not show it',
);
const pathShare = await fetch(`${ORIGIN}/api/teambrain/cli/membership`, {
	body: JSON.stringify({ broadcasting: true, projects: ['/srv/app'], team_id: teamId }),
	headers: { Authorization: `Bearer ${ada.connection.syncToken}`, 'X-User-Id': 'ada' },
	method: 'POST',
});
check(pathShare.status === 400, 'a path is not a project name', pathShare.status);

ada.queueDelete(cacheNote);
await ada.push();
check(
	!(await visible(grace)).some((m) => m.title.startsWith('Shelf labels')),
	'deleting a note locally removes it from the team',
);

must(
	await tb.updateTeamBrainMembership(
		ada.connection,
		{ broadcasting: false, projects: [], teamId },
		T,
	),
);
check((await visible(grace)).length === 0, 'turning sharing off hides everything at once');

must(
	await tb.updateTeamBrainMembership(
		ada.connection,
		{ broadcasting: true, projects: null, teamId },
		T,
	),
);
await Bun.sleep(20);
ada.note('brand-new-repo', 'New repo note', 'share-all covers new projects');
await ada.push();
check(
	(await visible(grace)).some((m) => m.title === 'New repo note'),
	'share-all covers new projects',
);

for (const [projects, title] of [
	[['brand-new-repo'], 'Written before narrowing'],
	[null, 'Written before widening'],
]) {
	ada.note('brand-new-repo', title, 'still on the laptop when the choice changes');
	await Bun.sleep(20);
	must(await share(projects));
	await ada.push();
	check(
		(await visible(grace)).some((m) => m.title === title),
		`${title}: a project shared all along stays shared`,
	);
}

ada.note('old-repo', 'Older than sharing', 'opened by an owner');
await ada.push();
await teamDb("UPDATE share SET since = now() WHERE user_id = 'ada'");
const closed = !(await visible(grace)).some((m) => m.title === 'Older than sharing');
await run('open', 'ada');
check(
	closed && (await visible(grace)).some((m) => m.title === 'Older than sharing'),
	'an owner can open every older note a person shares',
);

const quote = {
	evidence: '2026-12-23 10:00 | PRIVATE_QUOTE',
	status: 'doing',
	task: 'PRIVATE_QUOTE',
};
for (const [project, listName] of [
	['webapp', 'my-focus'],
	['webapp', 'my-rules'],
	['webapp', 'agent-lifecycle'],
	['home', 'owner-goals'],
	['home', 'owner-goals/2026-12-01'],
	['__top_of_mind__', 'top-of-mind:items'],
	['__my_work__', '__my_work_v1:records'],
	['webapp', 'owner-goals-planning'],
])
	ada.store.appendWorkStateEntry({
		fields: listName === 'owner-goals-planning' ? { status: 'todo', task: 'An own list' } : quote,
		listName,
		project,
	});
await ada.push();
const wide = must(await tb.fetchTeamBrainBoard(grace.connection, teamId, T, true));
check(
	wide.lists.some((l) => l.name === 'owner-goals-planning') &&
		!JSON.stringify(wide).includes('PRIVATE_QUOTE'),
	"share-all leaves out claude-mem's own lists, which quote prompts",
	wide.lists.map((l) => l.name),
);

must(
	await tb.updateTeamBrainMembership(
		grace.connection,
		{ broadcasting: true, projects: null, teamId },
		T,
	),
);
await Bun.sleep(20);
const LONG = 'Fire it with cobalt, then fire the next one with cobalt. '.repeat(12);
for (let i = 0; i < 20; i++) ada.note('webapp', `Cobalt batch ${i}`, LONG);
ada.note('webapp', 'Kiln minimums', 'They left the recipe, see kiln.config.ts.');
ada.note('webapp', 'Paper quokka lantern', 'Fixed.');
ada.note('webapp', 'Two animals', 'A quokka met another quokka.');
grace.note('webapp', 'Kiln floor', 'It reads the dial before a batch.');
grace.note('webapp', 'Cobalt floor', 'Read cobalt before the batch.');
grace.note('webapp', 'Loading states', 'Wrap the chart in Suspense.');
await ada.push();
await grace.push();
await teamDb("INSERT INTO member (user_id, display_name) VALUES ('quiet', 'Quiet')");
await teamDb(`INSERT INTO membership (team_id, user_id) VALUES ('${teamId}', 'quiet')`);
await teamDb('ANALYZE observation');
const top = async (query, limit) =>
	must(await tb.searchTeamBrain(grace.connection, query, limit, T)).text;
const part = (text, name) => text.split('\n\n').find((block) => block.startsWith(`${name}:`)) ?? '';

const why = await searchText('why did we batch the kiln with cobalt?');
check(
	/^[^]*?Kiln minimums/.exec(why)?.[0].includes('Cobalt batch') === false,
	'a rare word counts more than common ones',
	why,
);
check(
	part(why, 'Ada').includes('Kiln minimums') &&
		part(why, 'Grace').includes('Kiln floor') &&
		!part(why, 'Ada').includes('Kiln floor'),
	'an answer is split by person',
	why,
);
const quokka = await searchText('quokka');
check(
	/Paper quokka[^]*Two animals/.test(quokka),
	'a word in the title counts more than two in the text',
	quokka,
);
const crowded = await top('Cobalt batch', 5);
check(
	part(crowded, 'Grace').includes('Cobalt floor'),
	"a person with a good note is in the answer beside another's twenty",
	crowded,
);
const alone = await searchText('recipe');
check(
	alone.includes('Kiln minimums') && /No close match: .*Grace/.test(alone),
	'an answer names the people with no close match',
	alone,
);
check(!alone.includes('Quiet'), 'but not one who shares nothing', alone);
check(
	!(await top('Cobalt batch', 1)).includes('No close match'),
	'and nobody when the answer had no room for them',
);
// Only in a large table does a common word stop picking notes.
await teamDb("UPDATE pg_class SET reltuples = 1e8 WHERE oid = 'observation'::regclass");
check(
	(await searchText('zzyzxq cobalt')).includes('Cobalt batch') &&
		(await searchText('Grace recipe cobalt')).includes('Cobalt floor'),
	'a word nobody used, or not the named person, does not empty the answer',
);
await teamDb('ANALYZE observation');
check(
	(await searchText('what does kiln.config.ts hold')).includes('Kiln minimums') &&
		(await searchText('<Suspense>')).includes('Loading states') &&
		(await searchText('ki\0ln kiln/zzyzxq')).includes('Kiln minimums'),
	'a file name, a tag, a stray NUL and words joined by a slash find their notes',
);
const missing = 'SELECT count(*) FROM embedding WHERE vector IS NULL';
const patience = Date.now() + 60_000;
while ((await teamDb(missing)) !== '0' && Date.now() < patience) await Bun.sleep(200);
check((await teamDb(missing)) === '0', 'every shared note gets its vector within a minute');
const pets = await searchText('two pets that ran into each other');
check(
	part(pets, 'Ada').includes('Two animals') && /No close match: .*Grace/.test(pets),
	'a question finds a note that says the same in other words',
	pets,
);
const mortgage = await searchText('mortgage rates in Norway');
check(!mortgage.includes('#'), 'a question nobody wrote about finds nothing', mortgage);
const both = await top('Ada Grace', 2);
check(
	part(both, 'Ada').includes('Two animals') &&
		part(both, 'Grace').includes('Loading states') &&
		!both.includes('No close match'),
	"names alone list each one's newest",
	both,
);
const many = await top('Cobalt batch', 50);
check(
	new Set(many.match(/Cobalt batch \d+/g)).size === 20,
	'a long answer shortens its notes instead of dropping some',
	many.length,
);
await teamDb("DELETE FROM membership WHERE user_id = 'quiet'; DELETE FROM member WHERE user_id = 'quiet'");

const shelf = ada.note('webapp', 'Shelves are oak', 'Pine bent.\nOak did not.', {
	facts: ['Oak holds forty bowls'],
	files_modified: ['/srv/ada/webapp/src/shelf/plan.ts'],
	files_read: ['/srv/ada/webapp/src/kiln/plan.ts'],
	subtitle: 'After a week of tests',
	type: 'decision',
});
const shelfSession = ada.store.db
	.prepare('SELECT memory_session_id AS m FROM observations WHERE id = ?')
	.get(shelf).m;
ada.observe(shelfSession, 'webapp', 'Oak smells of rain', '<li>'.repeat(3000));
await ada.push();
await teamDb(
	`WITH aged AS (UPDATE observation SET created_at = now() - interval '3 days' WHERE title = 'Kiln minimums' RETURNING id, created_at)
	 UPDATE embedding e SET created_at = aged.created_at FROM aged WHERE e.note_id = aged.id`,
);
const titlesIn = (text) =>
	[...text.matchAll(/^\\?#\d+ \S+ \[\w+\] (.*) · /gm)].map((m) => m[1]);
const only = async (query, ...titles) => {
	const text = await top(query, 50);
	check(
		titlesIn(text).join() === titles.join() && text.startsWith('Filters: '),
		`${query} finds only what it asks for`,
		text,
	);
};
await only('file:shelf/plan.ts', 'Shelves are oak');
await only('file:PLAN.ts oak', 'Shelves are oak');
await only('type:decision', 'Shelves are oak');
await only('type:decision file:kiln/plan.ts since:1h Ada', 'Shelves are oak');
check(
	!titlesIn(await top('since:2d kiln', 50)).includes('Kiln minimums') &&
		titlesIn(await top('since:4d kiln', 50)).includes('Kiln minimums'),
	'since: drops older notes',
);
check(
	(await searchText('type:decision Grace')) === 'Nothing found. Filters: type:decision, by Grace.',
	'an empty answer tells how a filter was read',
);
check(
	!(await searchText('since:yesterdayish kiln')).includes('Filters: '),
	'what only looks like a filter is an ordinary word',
);
const shelfId = (await searchText('type:decision')).match(/#(\d+) /)[1];
const open = await searchText(`note:${shelfId}`);
check(
	[
		'After a week of tests',
		'Oak did not.',
		'- Oak holds forty bowls',
		'file:/srv/ada/webapp/src/shelf/plan.ts',
	].every((kept) => open.includes(kept)),
	'note: opens a note with everything kept of it',
	open,
);
const next = open.match(/^- #(\d+) .* Oak smells of rain$/m)?.[1];
check(next !== undefined, 'and names what was written around it in the same session', open);
const tags = await searchText(`#${next}`);
check(
	tags.length > 7900 && tags.length <= 8000 && tags.endsWith("or a person's name."),
	'a note longer than the client accepts is cut before its footer',
	{ end: tags.slice(-200), units: tags.length },
);
console.log(`----- what an agent sees\n${open}\n-----`);
const briefing = must(await tb.fetchTeamBrief(grace.connection, 'webapp', T, teamId, true)).text;
check(
	briefing.startsWith('team_search ') &&
		briefing.split('\n').length === 7 &&
		briefing.length <= 2500,
	'a session brief teaches the search and shows six sessions of a person',
	briefing,
);
check(
	briefing.includes('[decision] Shelves are oak') && !briefing.includes('Oak smells of rain'),
	"a session's decision stands for it in the brief, not its latest note",
	briefing,
);

// The client's own upload job sends a picture, and its job for a second device gets it back.
const pictureId = crypto.randomUUID();
const webp = Buffer.from('UklGRhoAAABXRUJQVlA4TA0AAAAvAAAAEAcQERGIiP4HAA==', 'base64');
const copy = {
	byteLength: webp.length,
	height: 1,
	mimeType: 'image/webp',
	sha256: createHash('sha256').update(webp).digest('hex'),
	width: 1,
};
mkdirSync(join(ada.media.root, pictureId), { recursive: true });
for (const name of ['viewer', 'llm']) writeFileSync(join(ada.media.root, pictureId, `${name}.webp`), webp);
ada.store.db
	.prepare(
		`INSERT INTO media_attachments (id, replay_key, provenance, recipe, state, encoder_version, variants, created_at)
		 VALUES (?, 'r', ?, 'screenshot-v1', 'ready', 'sharp-0.35.5/vips-8.18.7', ?, 1)`,
	)
	.run(
		pictureId,
		JSON.stringify({
			attachment_id: pictureId,
			event_identity: { id: 'e', kind: 'platform_event' },
			platform: 'claude-code',
			recipe: 'screenshot-v1',
			source_index: 0,
			source_pointer: '/a',
			source_sha256: copy.sha256,
			source_shape: 'claude_read_base64',
			version: 1,
		}),
		JSON.stringify({ llm: copy, viewer: copy }),
	);
const mediaOf = (who) =>
	new MediaCloudClient({ baseUrl: ORIGIN, token: who.connection.syncToken });
const uploads = new MediaCloudSync(ada.store.db, ada.media, mediaOf(ada), {
	uploadsEnabled: () => true,
});
const sent = await uploads.drain();
check(sent.uploaded === 1, "the client's upload job sends a picture", sent);
const pictured = ada.note('webapp', 'A cracked bowl', 'The picture shows the crack.');
ada.store.db.prepare('UPDATE observations SET metadata = ? WHERE id = ?').run(
	JSON.stringify({
		cmem_media_v1: {
			attachments: [{ id: pictureId, inspection: 'inspected', label: 'event1_image1' }],
			version: 1,
		},
	}),
	pictured,
);
await ada.push();
const laptop = openDevice('ada-laptop', adaReady);
await laptop.client.pullOnce({ force: true, timeoutMs: 20_000 });
const expected = laptop.media.isUnresolvedReplica(pictureId);
await new MediaCloudReplicaResolver(laptop.media, mediaOf(ada)).resolve(pictureId);
check(
	expected && webp.equals(await laptop.media.readVariant(pictureId, 'viewer')),
	"a person's second device shows the picture",
	laptop.media.getMetadata(pictureId),
);
laptop.close();
const bowlId = (await searchText('cracked bowl')).match(/#(\d+) \S+ \[\w+\] A cracked bowl/)[1];
const link = (await searchText(`note:${bowlId}`)).match(/picture: (\S+)/)?.[1];
const follow = (headers) => fetch(link, { headers });
const followed = await follow({ Authorization: `Bearer ${grace.connection.syncToken}` });
check(
	followed.status === 200 && webp.equals(Buffer.from(await followed.arrayBuffer())),
	'a teammate opens the picture from the note',
	{ link, status: followed.status },
);
const strangers = [
	(await follow({})).status,
	(await follow({ 'Tailscale-User-Login': 'ada@example.com' })).status,
	(await mediaOf(grace).describe(pictureId)).kind,
];
check(strangers.join() === '401,401,final', 'nobody else does', strangers);
ada.store.db
	.prepare('INSERT INTO media_cloud_deletions (attachment_id, queued_at) VALUES (?, 1)')
	.run(pictureId);
const dropped = await uploads.drain();
check(
	dropped.deleted === 1 && (await teamDb('SELECT count(*) FROM picture')) === '0',
	'deleting it on the machine deletes it here',
	dropped,
);

// One page the sync service could send: a note that can never be stored must not hold up the ones after it.
await run('invite', 'probe', 'Probe');
const page = await sendPage('probe', [
	noteOp(1, 'no-payload', null),
	noteOp(2, 'bad-date', { created_at_epoch: '18446744073709551615' }),
	noteOp(3, 'null-fields', { memory_session_id: null, project: null, title: null, type: null }),
	noteOp(4, randomBytes(8000).toString('hex'), {}),
	{ body: `{"kind":"observation","deep":${'['.repeat(9000)}${']'.repeat(9000)}}`, seq: '5' },
	noteOp(6, 'null-facts', { facts: null }),
	noteOp(7, 'nul', { title: 'NUL \0 and half a pair \uD83D' }),
	noteOp(8, 'plain', {}),
]);
const kept = await teamDb(
	"SELECT string_agg(doc_id, ',' ORDER BY id) FROM observation WHERE user_id = 'probe'",
);
check(
	page.status === 200 && kept === 'null-facts,nul,plain',
	'a note the database refuses is skipped and the rest go on',
	{ kept, status: page.status },
);

// A restored backup misses what came after it. Moving to a new epoch makes each client upload it again.
const inTeam = async (title) => (await visible(grace)).some((m) => m.title === title);
await $`/opt/contract/databases.sh save`.quiet();
ada.note('brand-new-repo', 'Written after the backup', 'only this laptop still has it');
await ada.push();
const beforeLoss = await inTeam('Written after the backup');
const syncAgain = async () => {
	await ada.client.pullOnce({ force: true, timeoutMs: 20_000 });
	await ada.push();
};
await $`/opt/contract/databases.sh restore same-epoch`.quiet();
await syncAgain();
check(
	beforeLoss && !(await inTeam('Written after the backup')),
	'  control: without a new epoch a restore loses the later note',
);
await $`/opt/contract/databases.sh restore new-epoch`.quiet();
await syncAgain();
check(
	await inTeam('Written after the backup'),
	'after a restore the client uploads the later note again',
);
check((await joinTeam(unusedLink)) === null, 'an invite from before the restore is refused');

await run('add', 'Pottery', 'ada', 'grace');
const potteryId = await teamDb("SELECT id FROM team WHERE name = 'Pottery'");
const twoTeams = must(await tb.fetchTeamBrainStatus(ada.connection, T, true));
check(
	twoTeams.length === 2 && JSON.stringify(twoTeams).includes(teamId) && JSON.stringify(twoTeams).includes(potteryId),
	'status lists both teams',
	twoTeams,
);
must(await share(['webapp', 'brand-new-repo']));
must(await tb.updateTeamBrainMembership(
	ada.connection,
	{ broadcasting: true, projects: ['pottery'], teamId: potteryId },
	T,
));
await Bun.sleep(20);
ada.note('webapp', 'Porcelain plates', 'A new plate');
ada.note('pottery', 'Porcelain vases', 'A new vase');
ada.store.appendWorkStateEntry({
	fields: { status: 'todo', task: 'Shape a vase' },
	listName: 'vases',
	project: 'pottery',
});
await ada.push();
const companyNotes = await visible(grace);
const potteryNotes = await visible(grace, potteryId);
check(
	companyNotes.some((m) => m.title === 'Porcelain plates') &&
		!companyNotes.some((m) => m.title === 'Porcelain vases') &&
		potteryNotes.some((m) => m.title === 'Porcelain vases') &&
		!potteryNotes.some((m) => m.title === 'Porcelain plates'),
	'memories show the selected team',
);
const companyBoard = must(await tb.fetchTeamBrainBoard(grace.connection, teamId, T, true));
const potteryBoard = must(await tb.fetchTeamBrainBoard(grace.connection, potteryId, T, true));
check(
	!companyBoard.lists.some((l) => l.name === 'vases') &&
		potteryBoard.lists.some((l) => l.name === 'vases'),
	'boards show the selected team',
);
const porcelain = await searchText('porcelain');
check(
	porcelain.includes('Porcelain plates') && porcelain.includes('Porcelain vases'),
	'a search covers both teams',
	porcelain,
);
must(await tb.leaveTeamBrainTeam(ada.connection, potteryId, T));
check(
	must(await tb.fetchTeamBrainStatus(ada.connection, T, true)).length === 1 &&
		(await visible(grace)).some((m) => m.title === 'Porcelain plates') &&
		(await visible(grace, potteryId)).length === 0,
	'leaving one team keeps the other',
);
must(await tb.leaveTeamBrainTeam(ada.connection, teamId, T));
const left = await teamDb(
	"SELECT (SELECT count(*) FROM observation WHERE user_id = 'ada') + (SELECT count(*) FROM work_entry WHERE user_id = 'ada')",
);
check(left === '0', "leaving deletes the person's notes and lists", left);
check(
	must(await tb.fetchTeamBrainStatus(ada.connection, T)).length === 0,
	'after leaving, status lists no team',
);

const returnLink = await run('invite', 'grace', 'Grace');
await run('revoke', 'grace');
const gone = await tb.fetchTeamBrief(grace.connection, 'webapp', T);
check(!gone.ok && gone.kind === 'refused', 'a revoked person loses access at once', gone);
check((await joinTeam(returnLink)) === null, 'and cannot return with an unused invite');
const nobody = await $`${SERVER} revoke gracee`.nothrow().quiet();
check(nobody.exitCode !== 0, 'revoking a name that is not a member fails', nobody.exitCode);

ada.close();
grace.close();
// Its first report comes about 9 seconds after the server starts.
await Bun.sleep(Math.max(0, 15_000 - performance.now()));
maker.stop(true);
check(reports === 0, "the model's library reports nothing to its maker", reports);
console.log(failed ? `\n${failed} FAILED` : '\nALL PASSED');
process.exitCode = failed ? 1 : 0;
