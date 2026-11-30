import plugin from "./src/index.ts";

let failures = 0;
function check(label: string, ok: boolean, detail = "") {
  console.log(`${ok ? "ok  " : "FAIL"}  ${label}${detail ? ` — ${detail}` : ""}`);
  if (!ok) failures++;
}

const projects = new Map<string, any>();
const server = Bun.serve({
  port: 3999,
  async fetch(req) {
    if (req.headers.get("Authorization") !== "Bearer e2e-token") {
      return Response.json({ error: "missing bearer token" }, { status: 401 });
    }
    const url = new URL(req.url);
    if (url.pathname === "/projects" && req.method === "GET") {
      return Response.json([...projects.values()]);
    }
    if (url.pathname === "/projects" && req.method === "POST") {
      const body = (await req.json()) as any;
      const id = body.id || body.name.toLowerCase().replace(/[^a-z0-9\-.]/g, "-");
      if (projects.has(id)) {
        return Response.json({ error: `project "${id}": project already exists` }, { status: 409 });
      }
      const p = {
        id,
        name: body.name,
        description: body.description ?? "",
        createdAt: new Date().toISOString(),
      };
      projects.set(id, p);
      return Response.json(p, { status: 201 });
    }
    const del = url.pathname.match(/^\/projects\/(.+)$/);
    if (del && url.pathname !== "/projects" && req.method === "DELETE") {
      if (!projects.delete(decodeURIComponent(del[1]))) {
        return Response.json({ error: "project not found" }, { status: 404 });
      }
      return Response.json({ success: true });
    }
    return Response.json({ error: "not found" }, { status: 404 });
  },
});

const POISON_TOKEN_FILE = "/nonexistent/openkube-e2e-token";

function makeCtx(opts: Record<string, unknown> = {}) {
  const tools = new Map<string, any>();
  const commands = new Map<string, any>();
  const permissions = new Map<string, any[]>();
  const prompts: any[] = [];
  let contextHook: ((event: any) => void) | undefined;

  process.env.OPENKUBE_TOKEN_FILE = POISON_TOKEN_FILE;

  const ctx: any = {
    options: opts,
    tool: { async transform(cb: any) { cb({ add: (t: any) => tools.set(t.name, t) }); } },
    command: { async transform(cb: any) { cb({ add: (c: any) => commands.set(c.name, c) }); } },
    agent: {
      async transform(cb: any) {
        cb({
          list: () => [{ id: "build", permissions: [] }],
          update: (id: string, fn: (draft: any) => void) => {
            const draft = { id, permissions: [] as any[] };
            fn(draft);
            permissions.set(id, draft.permissions);
          },
        });
      },
    },
    session: {
      async prompt(input: any) { prompts.push(input); },
      async hook(name: string, cb: any) { if (name === "context") contextHook = cb; },
    },
  };
  return { ctx, tools, commands, permissions, prompts, contextHook: () => contextHook };
}

const authed = () => makeCtx({ host: "http://localhost:3999", apiToken: "e2e-token" });

console.log("--- registration: tools, commands, agent defaults, context hook ---");
{
  const { ctx, tools, commands, permissions } = authed();
  await plugin.setup(ctx);
  check("tools registered",
    [...tools.keys()].join(",") === "project_list,project_create,project_delete",
    [...tools.keys()].join(", "));
  check("commands registered",
    [...commands.keys()].join(",") === "projects,project-add,project-remove",
    [...commands.keys()].join(", "));
  const perms = permissions.get("build") ?? [];
  check("pod shell defaults prepended",
    perms[0]?.action === "shell" && perms[0]?.resource === "sudo *" && perms[0]?.effect === "deny");
  check("external volumes allowed",
    perms.some((r: any) => r.action === "external_directory" && r.resource === "/workspace/**") &&
    perms.some((r: any) => r.action === "external_directory" && r.resource === "/data/**"));
  check("install commands stay on ask",
    perms.some((r: any) => r.resource === "npm *" && r.effect === "ask") &&
    perms.some((r: any) => r.resource === "helm repo add *" && r.effect === "ask"));
}

console.log("\n--- project tool flows ---");
{
  const { ctx, tools } = authed();
  await plugin.setup(ctx);
  check("create",
    (await tools.get("project_create").execute({ name: "Homelab", description: "infra repos" })).content
      === "Created project homelab (Homelab).");
  try {
    await tools.get("project_create").execute({ name: "Homelab" });
    check("duplicate rejected", false);
  } catch (e: any) {
    check("duplicate rejected", String(e.message).includes("409"));
  }
  check("list shows project",
    (await tools.get("project_list").execute({})).content.includes("- homelab: Homelab — infra repos"));
  check("delete",
    (await tools.get("project_delete").execute({ id: "homelab" })).content === "Deleted project homelab.");
  check("list empty after delete",
    (await tools.get("project_list").execute({})).content.includes("No projects registered yet"));
}

console.log("\n--- commands admit rendered prompts to the session ---");
{
  const { ctx, commands, prompts } = authed();
  await plugin.setup(ctx);
  await commands.get("project-add").execute({
    sessionID: "ses_e2e", prompt: { text: "terraform-cloud my desc" }, delivery: "steer",
  });
  await commands.get("project-remove").execute({
    sessionID: "ses_e2e", prompt: { text: "old-proj" }, delivery: "queue",
  });
  await commands.get("projects").execute({
    sessionID: "ses_e2e", prompt: { text: "" }, delivery: "steer",
  });
  check("project-add carries arguments",
    prompts.length === 3 &&
    prompts[0].sessionID === "ses_e2e" &&
    prompts[0].delivery === "steer" &&
    prompts[0].text.includes("terraform-cloud my desc") &&
    prompts[0].text.includes("project_create"));
  check("project-remove names the project",
    prompts[1].text.includes("old-proj") && prompts[1].text.includes("project_delete") &&
    prompts[1].delivery === "queue");
  check("projects lists", prompts[2].text.includes("project_list"));
}

console.log("\n--- session context hook injects the base prompt ---");
{
  const { ctx, contextHook } = authed();
  await plugin.setup(ctx);
  const hook = contextHook();
  check("context hook registered", hook !== undefined);
  const event = { system: [] as any[] };
  hook?.(event);
  check("base prompt pushed as system text",
    event.system.length === 1 && String(event.system[0].text).includes("Openkube environment"));
}

console.log("\n--- missing host fails with guidance ---");
{
  const saved = process.env.OPENKUBE_HOST;
  process.env.OPENKUBE_HOST = "";
  const { ctx } = makeCtx({});
  try {
    await plugin.setup(ctx);
    check("missing host rejected", false);
  } catch (e: any) {
    check("missing host rejected", String(e.message).includes("OPENKUBE_HOST"));
  }
  process.env.OPENKUBE_HOST = saved ?? "";
}

console.log("\n--- auth: no token anywhere gets 401, not a crash ---");
{
  const saved = process.env.OPENKUBE_API_TOKEN;
  process.env.OPENKUBE_API_TOKEN = "";
  const { ctx, tools } = makeCtx({ host: "http://localhost:3999" });
  await plugin.setup(ctx);
  try {
    await tools.get("project_list").execute({});
    check("anonymous call rejected", false);
  } catch (e: any) {
    check("anonymous call rejected", String(e.message).includes("401"));
  }
  process.env.OPENKUBE_API_TOKEN = saved ?? "";
}

console.log("\n--- tokenFile: authorizes, trims, tolerates absence ---");
{
  const saved = process.env.OPENKUBE_API_TOKEN;
  process.env.OPENKUBE_API_TOKEN = "";
  const tmpFile = `/tmp/openkube-e2e-token-${process.pid}`;
  await Bun.write(tmpFile, "e2e-token\n");
  try {
    const good = makeCtx({ host: "http://localhost:3999", tokenFile: tmpFile });
    await plugin.setup(good.ctx);
    check("tokenFile authorizes",
      (await good.tools.get("project_list").execute({})).content !== undefined);

    const broken = makeCtx({ host: "http://localhost:3999", tokenFile: `${tmpFile}-missing` });
    await plugin.setup(broken.ctx);
    try {
      await broken.tools.get("project_list").execute({});
      check("missing token file => 401", false);
    } catch (e: any) {
      check("missing token file => 401", String(e.message).includes("401"));
    }
  } finally {
    await Bun.$`rm -f ${tmpFile}`.quiet();
  }
  process.env.OPENKUBE_API_TOKEN = saved ?? "";
}

server.stop();
if (failures > 0) {
  console.error(`\n${failures} E2E check(s) failed.`);
  process.exit(1);
}
console.log("\nAll E2E checks passed.");
