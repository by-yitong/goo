const fs = require('node:fs/promises');
const os = require('node:os');
const path = require('node:path');
const { spawn } = require('node:child_process');

async function main() {
 const code = process.env.VSCODE_EXECUTABLE || (process.platform === 'win32' ? path.join(process.env.LOCALAPPDATA, 'Programs', 'Microsoft VS Code', 'Code.exe') : 'code');
 const temp = await fs.mkdtemp(path.join(os.tmpdir(), 'goo-editor-'));
 const workspace = path.join(temp, 'workspace');
 const project = path.join(workspace, 'examples', 'basic');
 await fs.mkdir(path.join(project, 'utils'), { recursive: true });
 await fs.writeFile(path.join(project, 'go.mod'), 'module basic\n\ngo 1.27\n');
 await fs.writeFile(path.join(project, 'main.goo'), 'package main\nfunc main(){}\n');
 await fs.writeFile(path.join(project, 'caller.go'), 'package main\nfunc goCaller(){}\n');
 await fs.writeFile(path.join(project, 'utils', 'utils.goo'), 'package utils\npub func 获取数据() string { return "ok" }\nfunc 私有函数(){}\n');
 const reportFile = path.join(temp, 'report.json');
 const env = { ...process.env, GOO_EDITOR_TEST_REPORT: reportFile };
 delete env.ELECTRON_RUN_AS_NODE;
 const args = ['--new-window', '--user-data-dir=' + path.join(temp, 'profile'), '--extensions-dir=' + path.join(temp, 'extensions'), '--extensionDevelopmentPath=' + (process.env.GOO_TEST_EXTENSION_PATH || path.resolve(__dirname, '..')), '--extensionTestsPath=' + path.join(__dirname, 'suite.cjs'), '--disable-workspace-trust', '--skip-welcome', '--skip-release-notes', workspace];
 const child = spawn(code, args, { env, windowsHide: true, stdio: ['ignore', 'pipe', 'pipe'] });
 let output = '';
 child.stdout.on('data', data => { output = (output + data).slice(-16000); });
 child.stderr.on('data', data => { output = (output + data).slice(-16000); });
 const exit = await new Promise((resolve, reject) => { child.on('error', reject); child.on('exit', resolve); });
 const report = await fs.readFile(reportFile, 'utf8').then(JSON.parse).catch(() => null);
 console.log(JSON.stringify({ exitCode: exit, reportFile, ...report }, null, 2));
 if (exit !== 0 || !report || report.error) {
  console.error(output);
  process.exitCode = 1;
 }
}
main().catch(error => { console.error(error); process.exitCode = 1; });
