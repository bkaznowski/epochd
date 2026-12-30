// Makes a clip from its recording: docs/demo/CLIP.mp4, CLIP.png (its last picture, shown
// before it plays) and, with --gif, CLIP.gif.
//
// Usage: node render.js CLIP [--gif]
const {chromium} = require('playwright');
const {execFileSync} = require('child_process');
const fs = require('fs');
const os = require('os');
const path = require('path');

const FPS = 10;
const CONTROLS = 84;
const [clip, gif] = process.argv.slice(2);

(async () => {
  const recording = JSON.parse(fs.readFileSync(path.join(__dirname, 'recordings', clip + '.json')));
  const out = path.join(__dirname, '../../docs/demo', clip);
  const tmp = fs.mkdtempSync(path.join(os.tmpdir(), 'epochd-demo-'));
  const browser = await chromium.launch();
  try {
    const page = await browser.newPage({viewport: {width: 1040, height: 1000}, deviceScaleFactor: 1.5});
    await page.goto('file://' + path.join(__dirname, 'player.html'));
    const seconds = await page.evaluate(([c, r]) => load(c, r), [clip, recording]);
    await page.evaluate(() => draw(0));
    // A video needs an even number of pixels each way.
    const height = 4 * Math.floor(await page.evaluate(() => document.body.scrollHeight) / 4);
    const frames = Math.round(seconds * FPS);
    for (let i = 0; i < frames; i++) {
      await page.evaluate(t => draw(t), i / FPS);
      await page.screenshot({path: `${tmp}/${String(i).padStart(4, '0')}.png`, clip: {x: 0, y: 0, width: 1040, height}});
    }
    // Players draw their controls over the bottom of a video, so leave room below the text.
    const strip = `pad=iw:ih+${CONTROLS}:0:0:0x15131f`;
    const ffmpeg = (...args) => execFileSync('ffmpeg', ['-y', '-loglevel', 'error', ...args]);
    const input = ['-framerate', String(FPS), '-i', `${tmp}/%04d.png`];
    fs.mkdirSync(path.dirname(out), {recursive: true});
    ffmpeg(...input, '-vf', strip, '-c:v', 'libx264', '-pix_fmt', 'yuv420p', '-preset', 'veryslow', '-tune', 'animation', '-crf', '24', '-movflags', '+faststart', out + '.mp4');
    ffmpeg('-i', `${tmp}/${String(frames - 1).padStart(4, '0')}.png`, '-vf', strip + ',split[a][b];[a]palettegen[p];[b][p]paletteuse=dither=none', out + '.png');
    if (gif === '--gif') {
      ffmpeg(...input, '-vf', 'scale=1040:-1:flags=lanczos,split[a][b];[a]palettegen=max_colors=160[p];[b][p]paletteuse=dither=none:diff_mode=rectangle', out + '.gif');
      execFileSync('gifsicle', ['-O3', '--batch', out + '.gif']);
    }
    console.log(`${clip}: ${seconds.toFixed(1)} seconds, ${1040 * 1.5}x${height * 1.5 + CONTROLS}`);
  } finally {
    await browser.close();
    fs.rmSync(tmp, {recursive: true});
  }
})();
