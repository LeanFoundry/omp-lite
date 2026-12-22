#!/usr/bin/env bun
// Generates models.json, omp-lite's model catalog, from omp's bundled catalog.
// scripts/install.sh copies bin/models.json to ~/.omp/agent/lite/models.json;
// regenerate and copy it to refresh prices and models without a rebuild.
//
// usage: bun scripts/gen-models-catalog.ts <oh-my-pi checkout> <output file>
//   e.g. bun scripts/gen-models-catalog.ts ../oh-my-pi bin/models.json
import * as path from "node:path";

const [ompDir, outFile] = process.argv.slice(2);
if (!ompDir || !outFile) {
	console.error("usage: bun scripts/gen-models-catalog.ts <oh-my-pi checkout> <output file>");
	process.exit(2);
}
const src = path.resolve(ompDir, "packages/catalog/src");
const catalog = await import(path.join(src, "index.ts"));
const taxonomy = await import(path.join(src, "compat/taxonomy.ts"));
const auth = await import(path.join(src, "compat/auth.ts"));
const providerRules = await import(path.join(src, "compat/providers.ts"));
const anthropic = await import(path.join(src, "compat/anthropic.ts"));
const catalogPolicy = await import(path.join(src, "compat/catalog-policy.ts"));
const clinePass = await import(path.join(src, "wire/cline-pass.ts"));
const pkg = await Bun.file(path.resolve(ompDir, "packages/catalog/package.json")).json();

type Model = {
	id: string;
	name?: string;
	api: string;
	provider: string;
	baseUrl?: string;
	reasoning?: boolean;
	thinking?: { mode?: string; efforts?: string[]; defaultLevel?: string; requiresEffort?: boolean };
	input?: string[];
	cost: { input: number; output: number; cacheRead: number; cacheWrite: number };
	pricingStatus?: string;
	contextWindow?: number;
	maxTokens?: number;
};

const providers: Record<string, unknown[]> = {};
for (const provider of catalog.getBundledProviders() as string[]) {
	providers[provider] = (catalog.getBundledModels(provider) as Model[]).map(m => ({
		id: m.id,
		name: m.name,
		api: m.api,
		baseUrl: m.baseUrl,
		reasoning: m.reasoning || undefined,
		thinking: m.thinking
			? {
					mode: m.thinking.mode,
					efforts: m.thinking.efforts,
					defaultLevel: m.thinking.defaultLevel,
					requiresEffort: m.thinking.requiresEffort || undefined,
				}
			: undefined,
		input: m.input,
		cost: m.cost,
		pricingStatus: m.pricingStatus,
		contextWindow: m.contextWindow,
		maxTokens: m.maxTokens,
	}));
}

// The proxy-reference index omp uses to price custom models: lowercase id
// (exact) or scoped-id suffix alias -> "provider/id" of the reference model.
const index = catalog.getBundledModelReferenceIndex() as {
	exact: Map<string, Model>;
	suffixAlias: Map<string, Model>;
};
const refs = (map: Map<string, Model>) =>
	Object.fromEntries([...map].map(([key, m]) => [key, `${m.provider}/${m.id}`]));

// Trailing markers omp strips from a custom id before looking it up again.
const discovery = taxonomy.discoveryVocabulary();
const collapse = taxonomy.collapseVocabulary();
const suffixes = new Set<string>([
	...discovery.billingVariantSuffixes,
	...[...discovery.trailingMarkers, ...discovery.referenceOnlyTrailingMarkers].flatMap((m: string) => [
		`-${m}`,
		`:${m}`,
	]),
	...collapse.suffixes.map((r: { suffix: string }) => r.suffix),
	...collapse.routingVariants.map((r: { suffix: string }) => r.suffix),
]);

// The /login list: omp's paste-an-API-key providers in /login order, with the
// validation probe each runs. omp-lite ports the probes (internal/login); the
// generator throws on anything it does not know, so a new omp rule cannot
// reach a binary that would mishandle it. Resolved here: the anthropic-version
// (a function of the base URL) and the cline-pass client headers.
type Validate = {
	kind: string;
	label?: string;
	baseUrl?: string;
	url?: string;
	headersHook?: string;
	[field: string]: unknown;
};
type AuthProvider = {
	id: string;
	name: string;
	connectedName?: string;
	storeAs?: string;
	showInLoginList?: boolean;
	listedFrom?: number;
	disabled?: string;
	disabledFrom?: number;
	loginWarning?: string;
	login?: {
		kind: string;
		authUrl?: string;
		instructions?: string;
		prompt: string;
		placeholder?: string;
		emptyFallback?: string;
		normalize?: string;
		validate?: Validate;
	};
};
// The validate keys internal/login reads per kind. A key outside its kind's
// list means omp's rule gained behaviour the port lacks, so the generator stops.
const COMMON_KEYS = ["label", "optional", "trustForbidden", "headersHook"];
const VALIDATE_KEYS: Record<string, string[]> = {
	"chat-completions": [...COMMON_KEYS, "baseUrl", "model", "tolerateModelDenied", "maxTokensField", "maxTokens"],
	"anthropic-messages": [...COMMON_KEYS, "baseUrl", "model"],
	"models-endpoint": [...COMMON_KEYS, "url", "baseUrlEnv", "baseUrlAppend", "baseUrlPath", "model"],
	systemone: [...COMMON_KEYS, "url", "model"],
	none: [],
};
const HEADER_HOOKS = ["cline-pass-client", "coreweave-project"];

function loginValidate(id: string, v: Validate): Validate {
	const allowed = VALIDATE_KEYS[v.kind];
	if (!allowed) throw new Error(`${id}: unknown validate kind ${v.kind}`);
	for (const key of Object.keys(v)) {
		if (key !== "kind" && !allowed.includes(key)) throw new Error(`${id}: validate kind ${v.kind} has unsupported key ${key}`);
	}
	if (v.headersHook !== undefined && !HEADER_HOOKS.includes(v.headersHook)) {
		throw new Error(`${id}: unknown headers hook ${v.headersHook}`);
	}
	const out: Validate = { ...v };
	if (v.kind === "anthropic-messages") {
		const base = String(v.baseUrl).trim().replace(/\/+$/, "");
		out.anthropicVersion = anthropic.resolveAnthropicApiVersion(base.endsWith("/v1") ? base.slice(0, -3) : base);
	}
	if (v.headersHook === "cline-pass-client") out.headers = clinePass.clinePassClientHeaders();
	return out;
}

// Keep the generated file independent of the generating shell.
delete process.env.PI_ANTHROPIC_API_VERSION;
const logins = (auth.authProviders() as readonly AuthProvider[]).flatMap(p => {
	const login = p.login;
	if (login?.kind !== "api-key") return [];
	if (p.loginWarning !== undefined) throw new Error(`${p.id}: api-key login carries a loginWarning`);
	if (login.normalize !== undefined && login.normalize !== "strip-bearer") {
		throw new Error(`${p.id}: unknown normalize ${login.normalize}`);
	}
	return [
		{
			id: p.id,
			name: p.name,
			connectedName: p.connectedName,
			storeAs: p.storeAs,
			hidden: p.showInLoginList === false ? true : undefined,
			listedFrom: p.listedFrom,
			disabled: p.disabled,
			disabledFrom: p.disabledFrom,
			authUrl: login.authUrl,
			instructions: login.instructions,
			prompt: login.prompt,
			placeholder: login.placeholder,
			emptyFallback: login.emptyFallback,
			normalize: login.normalize,
			validate: login.validate ? loginValidate(p.id, login.validate) : undefined,
		},
	];
});

// Providers omp serves through code beside its generic transports (a credential
// exchange, request headers): a key or stored login alone does not make them
// usable in omp-lite, so `models` and the model picker skip them. omp has no
// list of them, so the generator reads the places omp dispatches on one. It
// reads omp's source as text (omp has no node_modules here) and throws when a
// pattern stops matching, so a refactor cannot silently empty the list.
const customProviders = new Set<string>();
// 1. Credentials that are not a bare bearer key.
for (const p of auth.authProviders() as { id: string; apiKeyFormat?: string }[]) {
	if (p.apiKeyFormat === "structured") customProviders.add(p.id);
}
// 2. Providers with a TypeScript transport beside their auth policy.
const registrySource = await Bun.file(path.resolve(ompDir, "packages/ai/src/registry/registry.ts")).text();
const transports = /const TRANSPORTS: Record<string, ProviderTransport> = \{([^}]*)\}/.exec(registrySource);
const transportIds = [...(transports?.[1] ?? "").matchAll(/^\t"?([\w-]+)"?:/gm)].map(m => m[1]);
if (transportIds.length === 0) throw new Error("registry.ts: no TRANSPORTS entries found");
for (const id of transportIds) customProviders.add(id);
// 3. Providers stream.ts dispatches by name to a dedicated handler, and the
// Kimi Code endpoints it dispatches by catalog policy.
const streamSource = await Bun.file(path.resolve(ompDir, "packages/ai/src/stream.ts")).text();
const streamIds = [...streamSource.matchAll(/^\tif \(model\.provider === "([\w-]+)"\) \{/gm)].map(m => m[1]);
if (!streamIds.includes("gitlab-duo") || !streamIds.includes("synthetic")) {
	throw new Error("stream.ts: the provider dispatch branches changed shape");
}
for (const id of streamIds) customProviders.add(id);
if (!/^\tif \(isKimiCodeEndpoint\(model\)\) \{/m.test(streamSource)) {
	throw new Error("stream.ts: the Kimi Code dispatch changed shape");
}
const kimiProviders = (catalog.getBundledProviders() as string[]).filter(provider =>
	(catalog.getBundledModels(provider) as Model[]).some(m => catalogPolicy.resolveCatalogPolicy(m).kimiCodeEndpoint === true),
);
if (kimiProviders.length === 0) throw new Error("no provider has a Kimi Code endpoint model");
for (const id of kimiProviders) customProviders.add(id);

// The environment variables omp reads a provider's API key from, in order
// (getEnvApiKey in packages/ai/src/env-api-key.ts): the provider entry's `env`,
// overridden by the auth rule's `env` when that lists names. An auth rule with
// an env hook (Anthropic Foundry, Bedrock, Vertex ADC) replaces the list with
// computed code, so such a provider has no list here.
const envKeys: Record<string, string[]> = {};
for (const [id, entry] of Object.entries(providerRules.providerEntries() as Record<string, { envVars?: string[] }>)) {
	if (entry.envVars?.length) envKeys[id] = entry.envVars;
}
for (const p of auth.authProviders() as readonly { id: string; env?: { vars?: string[]; hook?: string } }[]) {
	if (p.env?.hook !== undefined) delete envKeys[p.id];
	else if (p.env?.vars?.length) envKeys[p.id] = p.env.vars;
}

// Live discovery routes a discovered Command Code id to a transport with omp's
// api-routes table (apiRouteFor: routes in order, exact before prefix, then the
// default), and keeps its authored seed rows when the live roster replaces the
// catalog. Only exact and prefix matchers are ported; the generator stops on any
// other so a new matcher cannot reach a binary that would ignore it.
type ApiRoute = { api: string; match: { exact?: string[]; prefix?: string[]; [matcher: string]: unknown }; stripPrefix?: boolean };
const rules = await Bun.file(path.join(src, "compat/rules.json")).json();
const commandCodeRoutes = (
	rules.behavior.apiRoutes as { provider: string; routes: ApiRoute[]; default?: string }[]
).find(table => table.provider === "commandcode");
if (!commandCodeRoutes) throw new Error("rules.json: no commandcode api routes");
const apiRoutes = {
	commandcode: {
		default: commandCodeRoutes.default,
		routes: commandCodeRoutes.routes.map(route => {
			const unsupported = Object.keys(route.match).filter(key => key !== "exact" && key !== "prefix");
			if (unsupported.length > 0 || route.stripPrefix) {
				throw new Error(`commandcode api route ${route.api} uses unsupported matcher ${unsupported.join(",") || "stripPrefix"}`);
			}
			return { api: route.api, exact: route.match.exact, prefix: route.match.prefix };
		}),
	},
};
const discoverySeeds = { commandcode: providerRules.seedModels("commandcode").map((m: { id: string }) => m.id) };

const out = {
	version: 1,
	generatedAt: new Date().toISOString(),
	source: `@oh-my-pi/pi-catalog ${pkg.version} (${catalog.getBundledCatalogHash()})`,
	providers,
	references: refs(index.exact),
	aliases: refs(index.suffixAlias),
	suffixes: [...suffixes].sort(),
	logins,
	customProviders: [...customProviders].sort(),
	envKeys,
	apiRoutes,
	discoverySeeds,
};
await Bun.write(outFile, `${JSON.stringify(out)}\n`);
const models = Object.values(providers).reduce((n, list) => n + list.length, 0);
console.log(
	`${outFile}: ${Object.keys(providers).length} providers, ${models} models, ${index.exact.size} references, ${logins.length} logins, ${Object.keys(envKeys).length} env lists`,
);
