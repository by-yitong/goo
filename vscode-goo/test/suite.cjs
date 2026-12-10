const assert = require('node:assert/strict');
const fs = require('node:fs');
const path = require('node:path');
const vscode = require('vscode');

const delay = ms => new Promise(resolve => setTimeout(resolve, ms));
const labels = result => (result?.items || []).map(item => typeof item.label === 'string' ? item.label : item.label.label);
async function replace(doc, text) {
 const edit = new vscode.WorkspaceEdit();
 edit.replace(doc.uri, new vscode.Range(doc.positionAt(0), doc.positionAt(doc.getText().length)), text);
 assert.equal(await vscode.workspace.applyEdit(edit), true);
}
async function eventually(check, description) {
 let error;
 for (let attempt = 0; attempt < 40; attempt++) {
  try { return await check(); } catch (err) { error = err; }
  await delay(250);
 }
 throw new Error(description, { cause: error });
}
exports.run = async () => {
 const report = { checks: [] };
 const record = name => report.checks.push(name);
 try {
  const extension = vscode.extensions.getExtension('goo.goo');
  assert.ok(extension);
  await extension.activate();
  const project = path.join(vscode.workspace.workspaceFolders[0].uri.fsPath, 'examples', 'basic');
  const uri = name => vscode.Uri.file(path.join(project, name));
  let doc = await vscode.workspace.openTextDocument(uri('main.goo'));
  await vscode.window.showTextDocument(doc);
  for (const language of ['goo']) {
   const words = ['package', 'func', 'string', 'return', '绘制线条', 'huizhixiantiao', 'hzxt', '变量_2', 'x变量'];
   const sample = await vscode.workspace.openTextDocument({ language, content: words.join('\n') });
   for (let line = 0; line < words.length; line++) {
    const word = words[line];
    const range = sample.getWordRangeAtPosition(new vscode.Position(line, word.length));
    assert.ok(range, language + ' cannot identify ' + word);
    assert.equal(sample.getText(range), word);
   }
   record(language + ' word boundaries');
  }
  const completion = async (source, want, extra) => {
   await replace(doc, source);
   return eventually(async () => {
    const result = await vscode.commands.executeCommand('vscode.executeCompletionItemProvider', doc.uri, doc.positionAt(source.length));
    assert.ok(labels(result).includes(want), 'Missing ' + want + ': ' + labels(result));
    if (extra) extra(result);
    return result;
   }, 'Editor completion failed: ' + want);
  };
  for (const [source, want] of [
   ['pac', 'package'],
   ['package main\nfu', 'func'],
   ['package main\nfunc value() str', 'string'],
   ['package main\nfunc value() string { ret', 'return']
  ]) await completion(source, want);
  record('Go keyword and builtin completion');

  const full = 'package main\nimport "basic/utils"\nfunc main(){println(utils.获取数据())}\n';
  await replace(doc, full);
  await eventually(async () => {
   const definitions = await vscode.commands.executeCommand('vscode.executeDefinitionProvider', doc.uri, doc.positionAt(full.indexOf('获取数据')));
   assert.ok(definitions?.some(d => (d.targetUri || d.uri).fsPath.toLowerCase().endsWith('utils.goo')));
  }, 'Definition did not return to Goo source');
  record('Cross-package definition to Goo source');
  await eventually(async () => {
   const hover = await vscode.commands.executeCommand('vscode.executeHoverProvider', doc.uri, doc.positionAt(full.indexOf('println')));
   assert.ok(hover?.length);
  }, 'Hover unavailable');
  record('Hover');
  await eventually(async () => {
   const symbols = await vscode.commands.executeCommand('vscode.executeDocumentSymbolProvider', doc.uri);
   assert.ok(symbols?.some(s => s.name === 'main'));
  }, 'Document symbols unavailable');
  record('Document symbols');

  // .go files are no longer routed to the goo client (B plan): they keep
  // languageId 'go' and are served by the Go extension's own gopls, so
  // only .goo documents are exercised here.
  doc = await vscode.workspace.openTextDocument(uri('main.goo'));
  await vscode.window.showTextDocument(doc);
  await eventually(async () => assert.equal(doc.languageId, 'goo'), 'Goo document was not routed to Goo');
  await completion('package main\nimport "basic/utils"\nfunc caller(){utils.', '获取数据', result => {
   assert.ok(!labels(result).includes('私有函数'));
   const item = result.items.find(item => item.label === '获取数据');
   assert.equal(item.textEdit?.newText || item.insertText, '获取数据');
  });
  await completion('package main\nimport "basic/utils"\nfunc caller(){utils.hqsj', '获取数据');
  await completion('package main\nfunc caller(){utils.', '获取数据', result => {
   assert.ok(result.items.find(item => item.label === '获取数据').additionalTextEdits?.length);
  });
  record('main.goo package members, pinyin, visibility and auto import');
  // Exercise the editor's suggestion widget, including its replacement word range.
  doc = await vscode.workspace.openTextDocument(uri('main.goo'));
  const editor = await vscode.window.showTextDocument(doc);
  const source = 'package main\nfunc value() string { ret';
  await completion(source, 'return');
  editor.selection = new vscode.Selection(doc.positionAt(source.length), doc.positionAt(source.length));
  await vscode.commands.executeCommand('editor.action.triggerSuggest');
  await delay(750);
  await vscode.commands.executeCommand('acceptSelectedSuggestion');
  assert.equal(doc.getText(), source.slice(0, -3) + 'return');
  record('Suggestion widget acceptance replaces typed prefix');
  const prefix = 'package main\nfunc value() string { ';
  await vscode.commands.executeCommand('hideSuggestWidget');
  await replace(doc, prefix);
  editor.selection = new vscode.Selection(doc.positionAt(prefix.length), doc.positionAt(prefix.length));
  await vscode.commands.executeCommand('type', { text: 'ret' });
  await delay(1500);
  await vscode.commands.executeCommand('acceptSelectedSuggestion');
  assert.equal(doc.getText(), prefix + 'return');
  record('Typing automatically opens usable suggestions');
 } catch (error) {
  report.error = error.stack || String(error);
  if (error.cause) report.cause = error.cause.stack || String(error.cause);
  throw error;
 } finally {
  fs.writeFileSync(process.env.GOO_EDITOR_TEST_REPORT, JSON.stringify(report, null, 2));
 }
};
