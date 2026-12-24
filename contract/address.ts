/** Stands in for the reverse proxy: one address, the sync service under /v1 and this server under the rest. */
const targets = {
	'/api': 'http://127.0.0.1:8787',
	'/healthz': 'http://127.0.0.1:8787',
	'/v1': 'http://127.0.0.1:8080',
};

Bun.serve({
	fetch(request) {
		const url = new URL(request.url);
		const target = Object.entries(targets).find(
			([path]) => url.pathname === path || url.pathname.startsWith(`${path}/`),
		)?.[1];
		if (!target) return new Response(null, { status: 404 });
		return fetch(new Request(`${target}${url.pathname}${url.search}`, request));
	},
	hostname: '127.0.0.1',
	port: Number(new URL(process.env.CMEM_PRO_ORIGIN!).port),
});
