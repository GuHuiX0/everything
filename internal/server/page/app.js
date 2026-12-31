"use strict";

// File names are data from the disk. They are only ever assigned to textContent.

const $ = (id) => document.getElementById(id);
const query = $("query"), kind = $("kind"), hits = $("hits"), summary = $("summary");
const number = new Intl.NumberFormat();
const time = new Intl.DateTimeFormat(undefined, { dateStyle: "short", timeStyle: "short" });

// The token arrives in the fragment. Move it out of the address bar and the
// history, but keep it for when the page is reloaded.
if (location.hash.length > 1) {
  sessionStorage.setItem("token", location.hash.slice(1));
  history.replaceState(null, "", location.pathname);
}

async function get(path, signal) {
  const headers = { Authorization: "Bearer " + sessionStorage.getItem("token") };
  const response = await fetch(path, { headers, signal });
  const body = await response.json();
  if (response.status === 401) throw new Error("please open the complete address that qfind has printed.");
  if (!response.ok) throw new Error(body.error);
  return body;
}

function size(bytes) {
  const units = ["B", "KB", "MB", "GB", "TB"];
  let i = 0;
  for (; bytes >= 1024 && i < units.length - 1; i++) bytes /= 1024;
  return bytes.toFixed(i && bytes < 10 ? 1 : 0) + " " + units[i];
}

let paths = [], selected = -1, running;

async function search() {
  running?.abort();
  const mine = running = new AbortController();
  try {
    const params = new URLSearchParams({ q: query.value, kind: kind.value, limit: 200 });
    const result = await get("/api/search?" + params, mine.signal);
    show(result);
  } catch (error) {
    if (!mine.signal.aborted) fail(error);
  }
}

function fail(error) {
  // A TypeError is fetch's way of saying that nobody is listening.
  summary.textContent = error instanceof TypeError ? "qfind is not running any more." : "Error: " + error.message;
}

function show(result) {
  const text = [`${number.format(result.total)} found in ${(result.took_ns / 1e6).toFixed(1)} ms`];
  if (result.fuzzy) text.push("nothing contains exactly that, these names are similar");
  if (result.total > result.hits.length) text.push(`the best ${result.hits.length} are shown`);
  summary.textContent = text.join(" – ");
  paths = result.hits.map((hit) => hit.path);
  hits.replaceChildren(...result.hits.map((hit, i) => {
    const row = document.createElement("tr");
    const folder = hit.path.slice(0, hit.path.length - hit.name.length);
    const cells = [hit.name, folder, hit.is_dir ? "Folder" : size(hit.size), time.format(new Date(hit.mtime))];
    row.append(...cells.map((value) => {
      const cell = document.createElement("td");
      cell.textContent = cell.title = value;
      return cell;
    }));
    row.addEventListener("click", () => select(i));
    row.addEventListener("dblclick", copy);
    return row;
  }));
  select(paths.length ? 0 : -1);
}

function select(i) {
  hits.rows[selected]?.removeAttribute("aria-selected");
  selected = i;
  hits.rows[i]?.setAttribute("aria-selected", "true");
}

async function copy() {
  if (selected < 0) return;
  const path = paths[selected];
  await navigator.clipboard.writeText(path);
  summary.textContent = "Copied " + path;
}

addEventListener("keydown", (event) => {
  const step = { ArrowDown: 1, ArrowUp: -1 }[event.key];
  if (step && event.target !== kind) {
    event.preventDefault();
    select(Math.max(0, Math.min(paths.length - 1, selected + step)));
    hits.rows[selected]?.scrollIntoView({ block: "nearest" });
  } else if (event.key === "Enter") {
    copy().catch(fail);
  }
});
query.addEventListener("input", search);
kind.addEventListener("change", search);

async function status() {
  if (document.hidden) return;
  try {
    const s = await get("/api/status");
    const state = !s.current ? ", first scan is running…" : s.roots.some((root) => root.scanning) ? ", checking for changes…" : "";
    $("status").textContent = `${number.format(s.files)} files in ${number.format(s.dirs)} folders${state}`;
  } catch {
    $("status").textContent = "";
  }
}
status();
setInterval(status, 3000);
search();
