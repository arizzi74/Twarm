'use strict';

// Playwright exposes single-tap only. Use Chromium's native touch dispatcher
// and exercise the same DOM touch lists in WebKit, where CDP is unavailable.
async function touchSequence(page, frames, cancel = false) {
  if (page.context().browser().browserType().name() === 'chromium') {
    const input = await page.context().newCDPSession(page);
    try {
      for (const [i, points] of frames.entries()) {
        await input.send('Input.dispatchTouchEvent', {
          type: i === 0 ? 'touchStart' : 'touchMove',
          touchPoints: points.map(([x, y], id) => ({id, x, y})),
        });
      }
      await input.send('Input.dispatchTouchEvent', {type: cancel ? 'touchCancel' : 'touchEnd', touchPoints: []});
    } finally { await input.detach(); }
  } else {
    await page.evaluate(({frames, cancel}) => {
      const canvas = document.querySelector('#browser-display canvas');
      let last = [];
      function send(type, touches, changedTouches) {
        const event = new Event(type, {bubbles:true, cancelable:true});
        Object.assign(event, {touches, changedTouches, targetTouches:touches});
        canvas.dispatchEvent(event);
      }
      for (const [i, points] of frames.entries()) {
        last = points.map(([clientX, clientY], identifier) => ({target:canvas, identifier, clientX, clientY}));
        send(i ? 'touchmove' : 'touchstart', last, last);
      }
      send(cancel ? 'touchcancel' : 'touchend', [], last);
    }, {frames, cancel});
  }
}

async function pinch(page, x, y, from, to, cancel = false) {
  const frames = Array.from({length: 6}, (_, i) => {
    const half = (from + (to - from) * i / 5) / 2;
    return [[x - half, y], [x + half, y]];
  });
  await touchSequence(page, frames, cancel);
}

module.exports = {pinch, touchSequence};
