// Saves preview.html as docs/preview.png. Run: node scripts/demo/preview.js
const path = require('path');
const { chromium } = require('playwright');

(async () => {
  const browser = await chromium.launch();
  const page = await browser.newPage({ viewport: { width: 1280, height: 640 } });
  await page.goto('file://' + path.join(__dirname, 'preview.html'));
  await page.evaluate(() => document.fonts.ready);
  await page.screenshot({ path: path.join(__dirname, '../../docs/preview.png') });
  await browser.close();
})();
