// E2E sanity: drives the openkube plugin's hooks against a stub of the
// controller API, exactly as OpenCode would at runtime.
import plugin from "./src/index.ts";

// --- stub openkube controller --------------------------------------------
const projects = new Map<string, any>();
const server = Bun.serve({
  port: 3999,
  async fetch(req) {
    // Mirror the controller middleware: bearer required on every endpoint.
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
      const p = { id, name: body.name, description: body.description ?? "", createdAt: new Date().toISOString() };
      projects.set(id, p);
      return Response.json(p, { status: 201 });
    }
    const del = url.pathname.match(/^\/projects\/(.+)$/);
    if (del && req.method === "DELETE") {
      if (!projects.delete(decodeURIComponent(del[1]))) {
        return Response.json({ error: "project not found" }, { status: 404 });
      }
      return Response.json({ success: true });
    }
    return Response.json({ error: "not found" }, { status: 404 });
  },
});

// --- fake PluginInput ------------------------------------------------------
let registered = "";
const input: any = {
  experimental_workspace: { register: (type: string) => { registered = type; } },
};

const hooks = await plugin(input, { host: "http://localhost:3999", apiToken: "e2e-token" });

console.log("workspace adapter registered:", registered || "(none)");
console.log("tools:", Object.keys(hooks.tool ?? {}).join(", "));

console.log("\n--- /project-add flow: project_create ---");
console.log(await hooks.tool!.project_create.execute(
  { name: "Homelab", description: "infra repos" }, {} as any));

console.log("\n--- duplicate rejected ---");
try {
  await hooks.tool!.project_create.execute({ name: "Homelab" }, {} as any);
  console.log("ERROR: duplicate was accepted");
} catch (e: any) {
  console.log("rejected as expected:", String(e.message).slice(0, 90));
}

console.log("\n--- project_list ---");
console.log(await hooks.tool!.project_list.execute({}, {} as any));

console.log("\n--- project_delete ---");
console.log(await hooks.tool!.project_delete.execute({ id: "homelab" }, {} as any));
console.log(await hooks.tool!.project_list.execute({}, {} as any));

console.log("\n--- config hook injects commands ---");
const cfg: any = { command: { "my-existing": { description: "kept", template: "x" } } };
await hooks.config!(cfg);
console.log("commands now:", Object.keys(cfg.command).join(", "));

console.log("\n--- auth enforcement: plugin without token gets 401 ---");
{
  const anonHooks = await plugin(input, { host: "http://localhost:3999" });
  try {
    await anonHooks.tool!.project_list.execute({}, {} as any);
    console.log("ERROR: anonymous call unexpectedly succeeded");
  } catch (e: any) {
    console.log("rejected as expected:", String(e.message).slice(0, 60));
  }
}

server.stop();
