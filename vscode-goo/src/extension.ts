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
async function ensureClient(root: string): Promise<void> {
 const existing = starting.get(root); if (existing) return existing;
 const start = async (): Promise<void> => {
  const config = vscode.workspace.getConfiguration('goo', vscode.Uri.file(root));
  const bundled = extensionContext.asAbsolutePath(path.join('server', process.platform === 'win32' ? 'goo.exe' : 'goo'));
  const command = config.get<string>('serverPath') || (fs.existsSync(bundled) ? bundled : 'goo');
  const gopls = config.get<string>('goplsPath');
  const client = new LanguageClient('goo', 'Goo', {
   command, args: ['lsp'], transport: TransportKind.stdio,
   options: { env: { ...process.env, ...(gopls ? { GOO_GOPLS: gopls } : {}) } }
  }, {
   documentSelector: [
    { scheme: 'file', language: 'goo', pattern: root.replace(/\\/g, '/') + '/**/*.goo' },
    { scheme: 'file', language: 'goo-go', pattern: root.replace(/\\/g, '/') + '/**/*.go' }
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
 if (doc.uri.scheme !== 'file' || !['go', 'goo', 'goo-go'].includes(doc.languageId)) return;
 const root = await moduleRoot(doc.uri.fsPath); if (!root) return;
 if (doc.languageId === 'goo') { await ensureClient(root); return; }
 let containsGoo = starting.has(root);
 if (!containsGoo) {
  const files = await vscode.workspace.findFiles(new vscode.RelativePattern(root, '**/*.goo'), '**/{node_modules,vendor,.git}/**');
  for (const file of files) { if (await moduleRoot(file.fsPath) === root) { containsGoo = true; break; } }
 }
 if (!containsGoo) return;
 await ensureClient(root);
 if (doc.languageId === 'go' && !doc.isClosed) await vscode.languages.setTextDocumentLanguage(doc, 'goo-go');
}
export async function activate(context: vscode.ExtensionContext): Promise<void> {
 extensionContext = context;
 watcher = vscode.workspace.createFileSystemWatcher('**/*.{goo,go,mod,sum,work}');
 context.subscriptions.push(watcher);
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
