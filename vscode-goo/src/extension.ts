import * as vscode from 'vscode';
import * as fs from 'fs';
import * as path from 'path';
import { LanguageClient, TransportKind } from 'vscode-languageclient/node';

const clients = new Map<string, LanguageClient>();
const starting = new Map<string, Promise<void>>();
let extensionContext: vscode.ExtensionContext;
let watcher: vscode.FileSystemWatcher;

async function moduleRoot(file: string): Promise<string | undefined> {
 let dir = path.dirname(file);
 while (true) {
  if (fs.existsSync(path.join(dir, 'go.mod'))) return dir;
  const parent = path.dirname(dir); if (parent === dir) return undefined; dir = parent;
 }
}
function gooCommand(root: string): string {
 const config = vscode.workspace.getConfiguration('goo', vscode.Uri.file(root));
 const bundled = extensionContext.asAbsolutePath(path.join('server', process.platform === 'win32' ? 'goo.exe' : 'goo'));
 return config.get<string>('serverPath') || (fs.existsSync(bundled) ? bundled : 'goo');
}
function quoteArg(arg: string): string {
 return /[\s^$]/.test(arg) ? '"' + arg.replace(/"/g, '\\"') + '"' : arg;
}
async function ensureClient(root: string): Promise<void> {
 const existing = starting.get(root); if (existing) return existing;
 const start = async (): Promise<void> => {
  const command = gooCommand(root);
  const client = new LanguageClient('goo', 'Goo', {
   command, args: ['lsp'], transport: TransportKind.stdio
  }, {
   documentSelector: [
    { scheme: 'file', language: 'goo', pattern: root.replace(/\\/g, '/') + '/**/*.goo' }
   ],
   workspaceFolder: { uri: vscode.Uri.file(root), name: path.basename(root), index: 0 },
   synchronize: { fileEvents: watcher }, initializationOptions: { semanticTokens: true }
  });
  clients.set(root, client);
  extensionContext.subscriptions.push({ dispose: () => { void client.stop(); } });
  await client.start();
 };
 const promise = start(); starting.set(root, promise);
 try { await promise; } catch (error) { starting.delete(root); clients.delete(root); throw error; }
}
async function routeDocument(doc: vscode.TextDocument): Promise<void> {
 // Only .goo documents are routed to the goo client. Plain .go files keep
 // languageId 'go' and are served by the Go extension's own gopls.
 if (doc.uri.scheme !== 'file' || doc.languageId !== 'goo') return;
 const root = await moduleRoot(doc.uri.fsPath); if (!root) return;
 await ensureClient(root);
}
// Pasting JSON into a blank top-level area converts it to a struct
// declaration, like the Go extension's paste-JSON-as-struct. Only a
// single paste-like change whose whole text is a JSON object or array,
// landing at brace depth 0 on an otherwise blank line, converts.
let convertingPaste = false;
const initialisms: Record<string, string> = {
 id: 'ID', url: 'URL', api: 'API', json: 'JSON', xml: 'XML', html: 'HTML',
 http: 'HTTP', https: 'HTTPS', sql: 'SQL', ip: 'IP', ui: 'UI', uid: 'UID',
 uuid: 'UUID', cpu: 'CPU', gpu: 'GPU', os: 'OS',
};
function fieldName(key: string): string {
 const parts = key.split(/[^A-Za-z0-9]+/).filter(Boolean);
 let name = parts.map(p => initialisms[p.toLowerCase()] ||
  p.charAt(0).toUpperCase() + p.slice(1)).join('');
 if (!name || /^[0-9]/.test(name)) name = 'Field' + name;
 return name;
}
function jsonType(value: unknown, indent: string): string {
 if (value === null) return 'any';
 if (Array.isArray(value)) {
  if (value.length === 0) return '[]any';
  let elem = jsonType(value[0], indent);
  for (const item of value.slice(1)) {
   const t = jsonType(item, indent);
   if (t !== elem) elem = (elem === 'int' && t === 'float64') || (elem === 'float64' && t === 'int') ? 'float64' : 'any';
   if (elem === 'any') break;
  }
  // Merge object elements so later keys are not lost.
  if (value.every(v => v !== null && typeof v === 'object' && !Array.isArray(v))) {
   const merged: Record<string, unknown> = {};
   for (const item of value) Object.assign(merged, item as Record<string, unknown>);
   elem = jsonType(merged, indent);
  }
  return '[]' + elem;
 }
 switch (typeof value) {
  case 'string': return 'string';
  case 'boolean': return 'bool';
  case 'number': return Number.isInteger(value) ? 'int' : 'float64';
  case 'object': {
   const entries = Object.entries(value as Record<string, unknown>);
   if (entries.length === 0) return 'map[string]any';
   const used = new Set<string>();
   const fields = entries.map(([k, v]) => {
    // Distinct keys can map to one field name (user-id and user_id
    // both become UserID); suffix repeats so the struct compiles.
    let name = fieldName(k);
    for (let i = 2; used.has(name); i++) name = fieldName(k) + i;
    used.add(name);
    return `${indent}\t${name} ${jsonType(v, indent + '\t')} \`json:"${k}"\``;
   });
   return `struct {\n${fields.join('\n')}\n${indent}}`;
  }
  default: return 'any';
 }
}
function braceDepthBefore(text: string): number {
 let depth = 0;
 for (let i = 0; i < text.length; i++) {
  const c = text[i];
  if (c === '/' && text[i + 1] === '/') { while (i < text.length && text[i] !== '\n') i++; continue; }
  if (c === '/' && text[i + 1] === '*') { i = text.indexOf('*/', i + 2); if (i < 0) return depth; i++; continue; }
  if (c === '"' || c === "'" || c === '`') {
   i++;
   while (i < text.length && text[i] !== c) { if (text[i] === '\\' && c !== '`') i++; i++; }
   continue;
  }
  if (c === '{') depth++;
  else if (c === '}') depth--;
 }
 return depth;
}
async function convertPastedJson(event: vscode.TextDocumentChangeEvent): Promise<void> {
 if (convertingPaste || event.document.languageId !== 'goo') return;
 if (event.reason === vscode.TextDocumentChangeReason.Undo ||
  event.reason === vscode.TextDocumentChangeReason.Redo) return;
 if (event.contentChanges.length !== 1) return;
 const change = event.contentChanges[0];
 const text = change.text.trim();
 if (text.length < 2 || (text[0] !== '{' && text[0] !== '[')) return;
 let parsed: unknown;
 try { parsed = JSON.parse(text); } catch { return; }
 if (parsed === null || typeof parsed !== 'object') return;
 const doc = event.document;
 const lineBefore = doc.lineAt(change.range.start.line).text.slice(0, change.range.start.character);
 if (lineBefore.trim() !== '') return;
 const offset = doc.offsetAt(change.range.start);
 if (braceDepthBefore(doc.getText().slice(0, offset)) !== 0) return;
 const editor = vscode.window.visibleTextEditors.find(e => e.document === doc);
 if (!editor) return;
 // jsonType renders an empty object as map[string]any, right for a
 // field but not after "struct Root".
 const generated = Array.isArray(parsed)
  ? jsonType(parsed, '')
  : Object.keys(parsed).length === 0
   ? '{}'
   : jsonType(parsed, '').replace(/^struct /, '');
 const body = (Array.isArray(parsed) ? 'type ${1:Root} ' : 'struct ${1:Root} ') +
  generated.replace(/[$}\\]/g, '\\$&') + '\n$0';
 const inserted = new vscode.Range(change.range.start,
  doc.positionAt(offset + change.text.length));
 convertingPaste = true;
 try {
  await editor.insertSnippet(new vscode.SnippetString(body), inserted);
 } finally { convertingPaste = false; }
}
export async function activate(context: vscode.ExtensionContext): Promise<void> {
 extensionContext = context;
 // .go stays watched: .goo code may depend on .go packages, so the goo
 // server must hear about .go changes (didChangeWatchedFiles) to
 // invalidate its package loading. This is file watching only — .go
 // documents themselves are never routed to the goo client.
 watcher = vscode.workspace.createFileSystemWatcher('**/*.{goo,go,mod,sum,work}');
 context.subscriptions.push(watcher);
 // Code lens commands from the server: references count opens the
 // references view, run test runs `goo test` in a terminal.
 context.subscriptions.push(vscode.commands.registerCommand('goo.showReferences',
  async (uri: string, position: { line: number; character: number },
   locations: { uri: string; range: { start: { line: number; character: number }; end: { line: number; character: number } } }[]) => {
   await vscode.commands.executeCommand('editor.action.showReferences',
    vscode.Uri.parse(uri),
    new vscode.Position(position.line, position.character),
    locations.map(loc => new vscode.Location(vscode.Uri.parse(loc.uri),
     new vscode.Range(loc.range.start.line, loc.range.start.character, loc.range.end.line, loc.range.end.character))));
  }));
 context.subscriptions.push(vscode.commands.registerCommand('goo.runTest',
  (dir: string, args: string[]) => {
   let terminal = vscode.window.terminals.find(t => t.name === 'goo test' && !t.exitStatus);
   if (!terminal) terminal = vscode.window.createTerminal({ name: 'goo test', cwd: dir });
   terminal.show();
   terminal.sendText([gooCommand(dir), ...args].map(quoteArg).join(' '));
  }));
 context.subscriptions.push(vscode.workspace.registerTextDocumentContentProvider('goo-builtin', {
  provideTextDocumentContent: async () => {
   const client = clients.values().next().value;
   return client ? client.sendRequest<string>('goo/builtinSource', {}) : '';
  }
 }));
 context.subscriptions.push(vscode.workspace.onDidOpenTextDocument(doc => { void routeDocument(doc); }));
 context.subscriptions.push(vscode.workspace.onDidChangeTextDocument(event => { void convertPastedJson(event); }));
 context.subscriptions.push(watcher.onDidCreate(async uri => {
  if (uri.fsPath.endsWith('.goo')) {
   const root = await moduleRoot(uri.fsPath); if (root) await ensureClient(root);
   for (const doc of vscode.workspace.textDocuments) await routeDocument(doc);
  }
 }));
 const files = await vscode.workspace.findFiles('**/*.goo', '**/{node_modules,vendor,.git}/**');
 for (const file of files) { const root = await moduleRoot(file.fsPath); if (root) await ensureClient(root); }
 for (const doc of vscode.workspace.textDocuments) await routeDocument(doc);
}
export async function deactivate(): Promise<void> {
 await Promise.all([...clients.values()].map(client => client.stop()));
 clients.clear(); starting.clear();
}
