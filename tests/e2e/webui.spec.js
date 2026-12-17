// @ts-check
const { test, expect } = require('@playwright/test');
const { spawn, execFileSync } = require('child_process');
const net = require('net');
const path = require('path');
const fs = require('fs');

const REPO_ROOT = path.resolve(__dirname, '../..');
const MOCK_BIN = path.join(__dirname, '.mock_server_bin');
const MOCK_SRC = path.join(__dirname, 'mock_server.go');
const HTML_PATH = path.join(REPO_ROOT, 'pkg/web/static/index.html');

function getFreePort() {
  return new Promise((resolve, reject) => {
    const srv = net.createServer();
    srv.listen(0, '127.0.0.1', () => {
      const addr = srv.address();
      const port = typeof addr === 'object' && addr ? addr.port : 0;
      srv.close((err) => (err ? reject(err) : resolve(port)));
    });
    srv.on('error', reject);
  });
}

let serverProc = null;
let senderURL = '';
let receiverURL = '';

test.describe('FluteGo WebUI E2E Suite', () => {
  test.beforeAll(async () => {
    const senderPort = await getFreePort();
    const receiverPort = await getFreePort();
    senderURL = `http://127.0.0.1:${senderPort}`;
    receiverURL = `http://127.0.0.1:${receiverPort}`;

    execFileSync('go', ['build', '-o', MOCK_BIN, MOCK_SRC], {
      cwd: REPO_ROOT,
      stdio: 'inherit',
    });

    serverProc = spawn(
      MOCK_BIN,
      [
        '-sender-port', String(senderPort),
        '-receiver-port', String(receiverPort),
        '-html', HTML_PATH,
      ],
      { cwd: REPO_ROOT, stdio: ['ignore', 'pipe', 'pipe'] }
    );

    await new Promise((resolve, reject) => {
      let stdoutBuf = '';
      let stderrBuf = '';
      const timer = setTimeout(() => {
        reject(new Error(`Mock server startup timeout. stdout=${stdoutBuf} stderr=${stderrBuf}`));
      }, 10000);

      serverProc.stdout.on('data', (chunk) => {
        stdoutBuf += chunk.toString();
        if (stdoutBuf.includes('MOCK_SERVERS_READY')) {
          clearTimeout(timer);
          resolve();
        }
      });
      serverProc.stderr.on('data', (chunk) => {
        stderrBuf += chunk.toString();
      });
      serverProc.on('exit', (code) => {
        clearTimeout(timer);
        reject(new Error(`Mock server exited early with code ${code}: ${stderrBuf}`));
      });
    });
  });

  test.afterAll(async () => {
    if (serverProc && !serverProc.killed) {
      serverProc.kill('SIGTERM');
      await new Promise((resolve) => {
        const timer = setTimeout(() => {
          if (serverProc && !serverProc.killed) {
            serverProc.kill('SIGKILL');
          }
          resolve();
        }, 3000);
        serverProc.once('exit', () => {
          clearTimeout(timer);
          resolve();
        });
      });
    }
    if (fs.existsSync(MOCK_BIN)) {
      fs.unlinkSync(MOCK_BIN);
    }
  });

  test('1. Sender page loads, shows :3400, only NoCode/RaptorQ (no ReedSolomon)', async ({ page }) => {
    await page.goto(senderURL);

    await expect(page.locator('#section-sender')).toHaveClass(/active/);
    await expect(page.locator('#sender-dest-port')).toHaveText(':3400');
    await expect(page.locator('#sender-unified-port')).toContainText(':3400');
    await expect(page.locator('#conn-status')).toContainText('Connected');

    const fecOptions = await page.locator('#fec-select option').allTextContents();
    expect(fecOptions).toEqual(['RaptorQ', 'NoCode']);
    const bodyText = await page.locator('body').innerText();
    expect(bodyText).not.toContain('ReedSolomon');
  });

  test('2. Setting Dest IP updates status & header', async ({ page }) => {
    await page.goto(senderURL);

    await page.fill('#dest-ip-input', '10.20.30.40');
    await page.click('#set-dest-btn');

    await expect(page.locator('#dest-ip-status')).toContainText('✓ 已设置');
    await expect(page.locator('#sender-dest-ip')).toHaveText('10.20.30.40');
  });

  test('3. Redundancy Calculator computes for 10% loss / 1e-6 target and applies recommended ratio', async ({ page }) => {
    await page.goto(senderURL);

    await page.click('#open-calc-btn');
    await expect(page.locator('#calc-modal')).toHaveClass(/open/);

    await page.fill('#calc-filesize-input', '10485760');
    await page.fill('#calc-loss-input', '10');
    await page.fill('#calc-target-input', '1e-6');

    const calcResponsePromise = page.waitForResponse(
      (res) => res.url().includes('/api/redundancy/calc') && res.request().method() === 'POST'
    );
    await page.click('#calc-submit-btn');
    const calcResp = await calcResponsePromise;
    expect(calcResp.status()).toBe(200);
    const calcJson = await calcResp.json();
    expect(calcJson.recommendedPct).toBeGreaterThan(10);

    await expect(page.locator('#calc-result')).toHaveClass(/visible/);
    await expect(page.locator('#calc-rec-pct')).toContainText('%');
    await expect(page.locator('#calc-waste-info')).toBeVisible();

    const expectedPct = Math.ceil(calcJson.recommendedPct);
    const expectedRatio = (expectedPct / 100 + 1).toFixed(2);

    await page.click('#calc-apply-btn');
    await expect(page.locator('#calc-modal')).not.toHaveClass(/open/);
    await expect(page.locator('#redundancy-input')).toHaveValue(String(expectedPct));
    await expect(page.locator('#ratio-display')).toHaveText(expectedRatio);
  });

  test('4. Selecting priority high + SM4 encryption, queuing & sending transitions file via WS to completed table', async ({ page }) => {
    await page.goto(senderURL);
    await expect(page.locator('#conn-status')).toContainText('Connected');

    await page.selectOption('#priority-select', 'high');
    await page.check('#encrypt-toggle');
    await page.fill('#sm4-key-input', '00112233445566778899aabbccddeeff');

    await page.setInputFiles('#file-input', {
      name: 'mission-report.bin',
      mimeType: 'application/octet-stream',
      buffer: Buffer.from('FluteGo-E2E-Test-Payload-1234567890'),
    });

    const activeBody = page.locator('#sender-active-tbody');
    await expect(activeBody).toContainText('mission-report.bin');
    await expect(activeBody.locator('[data-testid="priority-badge"]').first()).toHaveText('高');
    await expect(activeBody.locator('[data-testid="encrypt-badge"]').first()).toHaveText('SM4');

    const sendRespPromise = page.waitForResponse(
      (res) => res.url().includes('/api/send') && res.request().method() === 'POST'
    );

    await activeBody.locator('[data-testid="send-file-btn"]').first().click();

    const sendResp = await sendRespPromise;
    expect(sendResp.status()).toBe(200);
    const sendJson = await sendResp.json();
    expect(sendJson.fileName).toBe('mission-report.bin');
    expect(sendJson.priority).toBe('high');
    expect(sendJson.encrypted).toBe(true);

    // WebSocket updates should transition the transfer into completed table with badges
    const doneBody = page.locator('#sender-done-tbody');
    await expect(doneBody).toContainText('mission-report.bin', { timeout: 5000 });
    await expect(doneBody.locator('[data-testid="priority-badge"]').first()).toHaveText('高');
    await expect(doneBody.locator('[data-testid="encrypt-badge"]').first()).toHaveText('SM4');
    await expect(page.locator('#sender-done-count')).toHaveText('1 file');
  });

  test('5. Receiver page shows Save Dir, SM2 verified badge, Diagnostics modal, and Audit Log chain verification', async ({ page }) => {
    await page.goto(receiverURL);

    await expect(page.locator('#section-receiver')).toHaveClass(/active/);
    await expect(page.locator('#recv-dest-port')).toHaveText(':3400');
    await expect(page.locator('#save-dir-input')).toHaveValue('/tmp/flute-recv');

    // Update save dir
    await page.fill('#save-dir-input', '/tmp/flute-e2e-out');
    await page.click('#set-save-dir-btn');
    await expect(page.locator('#save-dir-status')).toContainText('✓ 已设置');

    // Active & completed tables show SM2 verified badge, SM4 badge, and chunk progress
    const recvActive = page.locator('#recv-active-tbody');
    const recvDone = page.locator('#recv-done-tbody');
    await expect(recvActive).toContainText('stream-chunked.dat');
    await expect(recvActive).toContainText('2/4');
    await expect(recvDone).toContainText('signed-firmware.bin');
    await expect(recvDone).toContainText('4/4');
    await expect(recvDone.locator('[data-testid="sig-badge"]').first()).toHaveText('已验签');
    await expect(recvDone.locator('[data-testid="encrypt-badge"]').first()).toHaveText('SM4');
    await expect(recvDone.locator('[data-testid="recovered-badge"]').first()).toContainText('恢复 2');

    // Open Diagnostics modal for FDT #2
    await page.click('[data-testid="diag-btn-2"]');
    await expect(page.locator('#diag-modal')).toHaveClass(/open/);
    await expect(page.locator('#diag-title')).toContainText('signed-firmware.bin');
    await expect(page.locator('[data-testid="diag-last-packet"]')).toHaveText('2026-12-16T05:16:30Z');
    await expect(page.locator('[data-testid="diag-tail-latency"]')).toContainText('145.0 µs');
    await expect(page.locator('[data-testid="diag-gc-jitter"]')).toContainText('3 次');
    await expect(page.locator('[data-testid="diag-goroutines"]')).toHaveText('18 / 34 / 19');
    await expect(page.locator('[data-testid="diag-heap-alloc"]')).toContainText('24.00 MB');
    await expect(page.locator('#diag-chunks-tbody tr')).toHaveCount(4);
    await expect(page.locator('#diag-chunks-tbody')).toContainText('recovered');
    await page.click('#diag-close-btn');
    await expect(page.locator('#diag-modal')).not.toHaveClass(/open/);

    // Open Audit Log panel
    await page.click('#open-audit-btn');
    await expect(page.locator('#audit-panel')).toHaveClass(/open/);
    await expect(page.locator('#audit-chain-badge')).toHaveText('完整性校验通过');
    await expect(page.locator('#audit-total-count')).toHaveText('2 entries');
    await expect(page.locator('#audit-entries-tbody tr')).toHaveCount(2);
    await expect(page.locator('#audit-entries-tbody')).toContainText('RECV_COMPLETE');
    await page.click('#audit-close-btn');
    await expect(page.locator('#audit-panel')).not.toHaveClass(/open/);
  });
});
