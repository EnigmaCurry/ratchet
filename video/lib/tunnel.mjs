// Service addresses may be http(s):// or, as elsewhere in Ratchet,
// ssh://[user@]host[:port][/path]: a service bound to localhost on another
// machine, reached through an SSH port forward that lives as long as we do.

import { spawn, spawnSync } from "node:child_process";
import { createServer } from "node:net";

const tunnels = new Map(); // "target:port" -> Promise<local port>
const children = [];
const handedOver = []; // forwards an existing ssh ControlMaster carries for us

function freePort() {
  return new Promise((resolve, reject) => {
    const srv = createServer();
    srv.on("error", reject);
    srv.listen(0, "127.0.0.1", () => {
      const { port } = srv.address();
      srv.close(() => resolve(port));
    });
  });
}

async function open(target, remotePort) {
  const local = await freePort();
  const child = spawn(
    "ssh",
    ["-N", "-o", "ExitOnForwardFailure=yes", "-o", "BatchMode=yes", "-L", `${local}:127.0.0.1:${remotePort}`, target],
    { stdio: ["ignore", "ignore", "pipe"] }
  );
  children.push(child);
  let err = "";
  child.stderr.on("data", (d) => (err += d));
  // With a ControlMaster already running for the host, ssh hands the forward
  // to it and exits at once with status 0; the forward is cancelled on close.
  let exited = false;
  let failed = false;
  child.on("exit", (code) => {
    exited = true;
    if (code === 0) handedOver.push(["-O", "cancel", "-L", `${local}:127.0.0.1:${remotePort}`, target]);
    else failed = true;
  });
  for (let i = 0; i < 100; i++) {
    if (failed) throw new Error(`ssh tunnel to ${target} failed: ${err.trim() || "ssh exited"}`);
    try {
      await fetch(`http://127.0.0.1:${local}/`, { signal: AbortSignal.timeout(500) });
      return local;
    } catch (e) {
      if (e.cause?.code !== "ECONNREFUSED" && e.name !== "TimeoutError") return local; // something answered
    }
    await new Promise((r) => setTimeout(r, 100));
  }
  throw new Error(`ssh tunnel to ${target} did not come up`);
}

// Returns an http base URL with no trailing slash.
export async function resolveBase(raw, defaultPort, defaultPath) {
  raw = raw.trim().replace(/\/+$/, "");
  if (!raw.startsWith("ssh://")) return raw;
  const rest = raw.slice(6);
  const slash = rest.indexOf("/");
  const hostPort = slash < 0 ? rest : rest.slice(0, slash);
  const path = slash < 0 ? defaultPath : rest.slice(slash);
  const colon = hostPort.lastIndexOf(":");
  const target = colon < 0 ? hostPort : hostPort.slice(0, colon);
  const port = colon < 0 ? defaultPort : hostPort.slice(colon + 1);
  const key = target + ":" + port;
  if (!tunnels.has(key)) tunnels.set(key, open(target, port));
  return `http://127.0.0.1:${await tunnels.get(key)}${path}`;
}

export function closeTunnels() {
  for (const child of children) child.kill();
  for (const args of handedOver.splice(0)) spawnSync("ssh", args, { stdio: "ignore" });
}
