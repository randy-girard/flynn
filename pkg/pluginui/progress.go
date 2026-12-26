package pluginui

import (
	"encoding/json"
	"strings"
)

// ProgressScript keeps the copy progress of an app's followers up to date on a page. It
// reads api/progress of the plugin, {"followers": [{follower, ready, message, percent}]},
// and fills the .replica-status of each tr[data-instance].
func ProgressScript(appID string) string {
	// Unlike strconv.Quote, this leaves no "</script>" in the page.
	topic, _ := json.Marshal("app:" + strings.TrimSpace(appID) + "/progress")
	return `<script>
(function(){
  function show(cell, p){
    const msg = p.message || (p.ready ? 'ready' : (p.percent||0)+'%');
    const text = document.createElement('span');
    text.className = p.ready ? 'muted' : 'replica-progress-label';
    text.textContent = msg;
    if(p.ready){
      cell.replaceChildren(text);
      return;
    }
    const bar = document.createElement('progress');
    bar.max = 100;
    bar.value = p.percent||0;
    bar.setAttribute('aria-label', msg);
    const box = document.createElement('div');
    box.className = 'replica-progress';
    box.append(bar, text);
    cell.replaceChildren(box);
  }
  async function tick(){
    try {
      const r = await fetch('api/progress', {headers:{Accept:'application/json'}, credentials:'same-origin'});
      if(r.ok){
        const data = await r.json();
        const items = data.followers || [];
        document.querySelectorAll('tr[data-instance]').forEach(row => {
          const inst = row.getAttribute('data-instance');
          const cell = row.querySelector('.replica-status');
          if(!cell || !inst) return;
          const p = items.find(x => (x.follower||'').toLowerCase() === inst.toLowerCase());
          if(p) show(cell, p);
        });
      }
    } catch(e) {}
  }
  tick();
  const topic = ` + string(topic) + `;
  const s = document.createElement('script');
  s.src = '/api/live.js';
  s.onload = function(){
    if (window.FlynnLive && window.FlynnLive.watch) window.FlynnLive.watch(topic, tick);
  };
  document.head.appendChild(s);
})();
</script>`
}
