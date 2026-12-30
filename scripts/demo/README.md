# Demo clips

The short videos on the docs site, and the GIF in the README. Each covers one feature, so a
change to one means making only that clip again:

| Clip | Shown on | Needs, to record |
|------|----------|------------------|
| `faketime` | The `faketime` page, the overview and the README | Go |
| `scan` | The CLI page | Go, and access to GitHub: it scans [epochd-action-example](https://github.com/bkaznowski/epochd-action-example) |
| `inject` | The CLI page | Go, and root |
| `kubernetes` | The Kubernetes page | Go, and a test cluster (below) |

The commands and what they print are real: `record.py` runs them with the code in your
checkout and saves the result in `recordings/`. `render.js` then draws it. The typing is
animated, the colours are added, and long waits are shortened, except in `inject` and
`kubernetes`.

## Make a clip

You need Linux, Python 3, Node with [Playwright](https://playwright.dev) and its Chromium,
`ffmpeg`, `gifsicle` (for the GIF), and the Inter and JetBrains Mono fonts.

```bash
python3 scripts/demo/record.py scan        # run the commands again
node scripts/demo/render.js scan           # write docs/demo/scan.* and scan-phone.*

node scripts/demo/render.js faketime --gif # the README needs the GIF too
```

Each clip has a second version with larger text, for phones. If `render.js` prints a new width
or height, update it in the page.

To change only how a clip looks, edit `player.html` and run `render.js`. It needs no new
recording.

For `kubernetes`, [install epochd](https://bkaznowski.github.io/epochd/epochd.html#install)
on a test cluster, set `EPOCHD_URL` and `EPOCHD_TOKEN`, and start a service with two pods in
the `default` namespace:

```bash
kubectl create deployment shop --image=python:3-alpine --replicas=2 -- \
  python3 -c "$(cat scripts/demo/clock.py)"
```

## The link preview

`docs/preview.png` is the picture that sites show beside a link to epochd. To change it, edit
`preview.html` and run `node scripts/demo/preview.js`. GitHub has its own copy, which a person
uploads under **Settings → General → Social preview**.
