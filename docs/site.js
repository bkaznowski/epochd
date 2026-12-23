// Light syntax colouring for comments, strings and Go keywords.
document.querySelectorAll('pre code').forEach(el => {
  const comment = el.className === 'sh' ? /(?<![^\s])#.*/.source : /\/\/.*/.source;
  const re = new RegExp(`("(?:[^"\\\\\\n]|\\\\.)*"|'[^'\\n]*')|(${comment})|\\b(func|if|return|defer|err|nil|package|import|var)\\b`, 'g');
  const esc = s => s.replace(/&/g, '&amp;').replace(/</g, '&lt;');
  const text = el.textContent;
  let out = '', last = 0, m;
  while ((m = re.exec(text))) {
    if (m[3] && el.className !== 'go') continue;
    const cls = m[1] ? 'tk-s' : m[2] ? 'tk-c' : 'tk-k';
    out += esc(text.slice(last, m.index)) + `<span class="${cls}">${esc(m[0])}</span>`;
    last = re.lastIndex;
  }
  el.innerHTML = out + esc(text.slice(last));
});

// Mark the section being read in the "On this page" list.
const links = [...document.querySelectorAll('.toc a')];
if (links.length) {
  const mark = () => {
    let current = links[0];
    for (const a of links) {
      if (document.querySelector(a.hash).getBoundingClientRect().top < 120) current = a;
    }
    links.forEach(a => a.classList.toggle('on', a === current));
  };
  addEventListener('scroll', mark, { passive: true });
  mark();
}

// On narrow screens the current tab can start out of view.
const tabs = document.querySelector('.tabs');
const here = tabs.querySelector('[aria-current]');
if (here) tabs.scrollLeft = here.offsetLeft - tabs.offsetLeft - (tabs.clientWidth - here.offsetWidth) / 2;
