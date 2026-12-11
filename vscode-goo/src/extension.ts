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
