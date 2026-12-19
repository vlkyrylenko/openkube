import { Plugin } from "@opencode/plugin";

const DEFAULTS = {
  agents: ["sidekick", "turbo", "budget", "build"],
  reviewer: "reviewer",
  maxLaps: 3,
  settleMs: 1500,
};

const EDIT_TOOLS = new Set(["edit", "write", "patch", "apply_patch", "multiedit", "notebook_edit"]);

const CONTRACT = [
  "MANDATORY REVIEW PROTOCOL (enforced by the review-loop plugin):",
  "If this turn creates or modifies any file, you must run the `reviewer` subagent before ending it.",
  "Call the `subagent` tool with agent `reviewer` and a brief containing: the task as requested, every changed file with its path, and the instruction sources the work must comply with.",
  "If the reviewer ends with `VERDICT: FAIL`, fix the findings and run the reviewer again until it ends with `VERDICT: PASS`.",
  "A turn that goes idle with file changes and no passing review will be re-prompted by the system with synthetic messages, up to a fixed lap limit.",
].join(" ");

function verdictOf(text) {
  const lines = text.split("\n").map((l) => l.trim()).filter((l) => l.length > 0);
  const m = lines[lines.length - 1]?.match(/^VERDICT:\s*(PASS|FAIL)$/i);
  return m ? (m[1].toUpperCase() === "PASS" ? "PASS" : "FAIL") : null;
}

function assistantText(messages) {
  return messages
    .filter((m) => m.type === "assistant")
    .flatMap((m) => (m.content ?? []).filter((p) => p.type === "text").map((p) => p.text))
    .join("\n");
}

function editsSince(messages, since) {
  const files = [];
  let lastAt = 0;
  for (const m of messages) {
    if (m.type !== "assistant" || m.time.created < since) continue;
    const touched = new Set(m.snapshot?.files ?? []);
    for (const p of m.content ?? []) {
      if (p.type === "tool" && EDIT_TOOLS.has(p.name) && p.state?.status !== "error") {
        const file = p.state?.input?.path ?? p.state?.input?.filePath;
        if (typeof file === "string") touched.add(file);
      }
    }
    if (touched.size > 0) {
      files.push(...touched);
      lastAt = Math.max(lastAt, m.time.created);
    }
  }
  return { files, lastAt };
}

function truncate(text, max) {
  return text.length <= max ? text : `${text.slice(0, max)}…[truncated]`;
}

export default Plugin.define({
  id: "review-loop",
  async setup(ctx) {
    const opts = { ...DEFAULTS, ...(ctx.options ?? {}) };
    const gated = new Set(opts.agents);
    const laps = new Map();
    const timers = new Map();

    function lapState(sessionID, anchorId) {
      let st = laps.get(sessionID);
      if (!st || st.anchorId !== anchorId) {
        st = { anchorId, count: 0, exhausted: false };
        laps.set(sessionID, st);
      }
      return st;
    }

    async function nudge(sessionID, text, lap) {
      await ctx.session.synthetic({
        sessionID,
        text,
        metadata: { source: "review-loop", lap },
      });
    }

    async function evaluate(sessionID) {
      const info = await ctx.session.get({ sessionID });
      if (!info || info.parentID) return;
      const agent = info.agent ?? (await latestAssistantAgent(sessionID));
      if (!gated.has(agent)) return;

      const messages = await ctx.session.context({ sessionID });
      let anchor;
      for (const m of messages)
        if (m.type === "user" && m.metadata?.source !== "review-loop" && (!anchor || m.time.created >= anchor.time.created)) anchor = m;
      if (!anchor) return;

      const page = await ctx.session.list({ parentID: sessionID, limit: 50 });
      const active = (page.data ?? page).filter?.((s) => s.time.updated >= anchor.time.created) ?? [];
      if (active.some((c) => !c.time.idle || c.time.busy > c.time.idle)) return;

      const edited = [];
      let lastEditAt = 0;
      const collect = (found) => {
        edited.push(...found.files);
        lastEditAt = Math.max(lastEditAt, found.lastAt);
      };
      collect(editsSince(messages, anchor.time.created));
      for (const c of active) {
        if (c.agent === opts.reviewer) continue;
        collect(editsSince(await ctx.session.context({ sessionID: c.id }), anchor.time.created));
      }
      if (edited.length === 0) return;

      const st = lapState(sessionID, anchor.id);
      if (st.exhausted) return;

      const reviews = active.filter((s) => s.agent === opts.reviewer && s.time.created >= anchor.time.created);

      let latest = null;
      for (const c of reviews) {
        const text = assistantText(await ctx.session.context({ sessionID: c.id }));
        const verdict = verdictOf(text);
        if (!verdict) continue;
        if (!latest || c.time.idle >= latest.idle) latest = { idle: c.time.idle, verdict, text };
      }

      if (latest && latest.idle >= lastEditAt && latest.verdict === "PASS") return;

      const pending = await ctx.permission.list({ sessionID }).catch(() => []);
      if ((pending.data ?? pending).length > 0) return;

      if (st.count >= opts.maxLaps) {
        st.exhausted = true;
        const findings = latest?.verdict === "FAIL" ? `Unresolved findings:\n${truncate(latest.text, 1500)}` : "No reviewer verdict was obtained.";
        await nudge(
          sessionID,
          `REVIEW LOOP: the mandatory review was not satisfied within ${opts.maxLaps} laps. Do not invoke the reviewer again. End this turn by telling the user plainly that the file changes remain unreviewed or failed review, list the findings, and state that the review loop was exhausted. ${findings}`,
          st.count + 1,
        );
        console.log(`[review-loop] ${sessionID} exhausted after ${st.count} laps`);
        return;
      }

      st.count += 1;
      const files = truncate([...new Set(edited)].join(", "), 600);
      if (!latest) {
        await nudge(
          sessionID,
          `REVIEW LOOP (lap ${st.count}/${opts.maxLaps}): this turn changed files (${files}) but no reviewer run completed. Call the \`subagent\` tool with agent \`reviewer\` now. The brief must include the task as requested and every changed file. If the verdict is FAIL, fix and re-run; end only with VERDICT: PASS.`,
          st.count,
        );
      } else {
        await nudge(
          sessionID,
          `REVIEW LOOP (lap ${st.count}/${opts.maxLaps}): the reviewer did not pass the changes (${files}). Findings:\n${truncate(latest.text, 1500)}\nFix the findings, then run the \`reviewer\` subagent again. End this turn only with a passing verdict.`,
          st.count,
        );
      }
      console.log(`[review-loop] ${sessionID} nudge ${st.count} (anchor ${anchor.id})`);
    }

    async function latestAssistantAgent(sessionID) {
      const messages = await ctx.session.context({ sessionID });
      let agent;
      let created = 0;
      for (const m of messages) {
        if (m.type === "assistant" && m.agent && m.time.created >= created) {
          agent = m.agent;
          created = m.time.created;
        }
      }
      return agent;
    }

    function schedule(sessionID) {
      const existing = timers.get(sessionID);
      if (existing) clearTimeout(existing);
      timers.set(
        sessionID,
        setTimeout(() => {
          timers.delete(sessionID);
          evaluate(sessionID).catch((err) => console.error("[review-loop]", sessionID, err));
        }, opts.settleMs),
      );
    }

    function cancel(sessionID) {
      const existing = timers.get(sessionID);
      if (existing) {
        clearTimeout(existing);
        timers.delete(sessionID);
      }
    }

    await ctx.session.hook("context", (event) => {
      if (!gated.has(event.agent)) return;
      event.system.push({ type: "text", text: CONTRACT });
    });

    const types = ["session.idle", "session.status", "session.execution.started", "session.execution.interrupted"];
    const controller = new AbortController();
    void (async () => {
      for await (const event of ctx.event.subscribe({ types, signal: controller.signal })) {
        const sessionID = event.data?.sessionID;
        if (!sessionID) continue;
        if (event.type === "session.idle") schedule(sessionID);
        else cancel(sessionID);
      }
    })();

    return () => {
      controller.abort();
      for (const t of timers.values()) clearTimeout(t);
      timers.clear();
    };
  },
});
