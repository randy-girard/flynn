(function(){
  function optionFor(root, value){
    var opts=root.querySelectorAll('[role=option]');
    for(var i=0;i<opts.length;i++){
      if(opts[i].getAttribute('data-value')===value) return opts[i];
    }
    return null;
  }
  function selected(root){
    return Array.prototype.map.call(root.querySelectorAll('[role=option].is-selected'), function(el){ return el.getAttribute('data-value'); });
  }
  function resetCreate(menu){
    if(!menu) return;
    var toggle=menu.querySelector('.rich-select-create-toggle');
    var form=menu.querySelector('.rich-select-create-form');
    var input=menu.querySelector('.rich-select-create-input');
    if(toggle) toggle.hidden=false;
    if(form) form.hidden=true;
    if(input) input.value='';
  }
  function makeCustom(value){
    var li=document.createElement('li');
    li.setAttribute('role','option');
    li.className='rich-select-option';
    li.setAttribute('data-value',value);
    li.setAttribute('data-label',value);
    var head=document.createElement('span');
    head.className='rich-select-option-head';
    var label=document.createElement('span');
    label.className='rich-select-option-label';
    label.textContent=value;
    var tags=document.createElement('span');
    tags.className='rich-select-tags';
    var tag=document.createElement('span');
    tag.className='rich-select-tag';
    tag.textContent='custom';
    tags.appendChild(tag);
    head.appendChild(label);
    head.appendChild(tags);
    var desc=document.createElement('span');
    desc.className='rich-select-option-desc';
    desc.textContent='Custom value.';
    li.appendChild(head);
    li.appendChild(desc);
    return li;
  }
  function sync(root){
    var hidden=root.querySelector('input[type=hidden]');
    if(hidden) hidden.value=selected(root).join(',');
    var multiple=root.getAttribute('data-multiple')==='1';
    var trigger=root.querySelector('.rich-select-trigger');
    if(!trigger) return;
    var label=trigger.querySelector('.rich-select-trigger-label');
    var chips=trigger.querySelector('.rich-select-chips');
    var sel=selected(root);
    if(multiple && chips){
      chips.innerHTML='';
      if(sel.length===0){
        var ph=document.createElement('span');
        ph.className='rich-select-trigger-label is-placeholder';
        ph.textContent=root.getAttribute('data-placeholder')||'Select…';
        chips.appendChild(ph);
      } else {
        sel.forEach(function(val){
          var opt=optionFor(root, val);
          var chip=document.createElement('span');
          chip.className='rich-select-chip';
          var text=document.createElement('span');
          text.textContent=opt? (opt.getAttribute('data-label')||val) : val;
          chip.appendChild(text);
          var rm=document.createElement('button');
          rm.type='button';
          rm.className='rich-select-chip-remove';
          rm.setAttribute('aria-label','Remove '+text.textContent);
          rm.textContent='×';
          rm.addEventListener('click', function(e){
            e.preventDefault(); e.stopPropagation();
            if(opt) opt.classList.remove('is-selected');
            sync(root);
          });
          chip.appendChild(rm);
          chips.appendChild(chip);
        });
      }
      return;
    }
    if(label){
      var hit=sel[0]!==undefined ? optionFor(root, String(sel[0])) : null;
      label.textContent=hit? (hit.getAttribute('data-label')||sel[0]) : (root.getAttribute('data-placeholder')||'Select…');
      label.classList.toggle('is-placeholder', !hit);
    }
  }
  function pick(root, menu, opt, forceSelect){
    var multiple=root.getAttribute('data-multiple')==='1';
    if(multiple){
      if(forceSelect) opt.classList.add('is-selected');
      else opt.classList.toggle('is-selected');
    } else {
      menu.querySelectorAll('[role=option]').forEach(function(o){ o.classList.remove('is-selected'); });
      opt.classList.add('is-selected');
      closeAll();
    }
    sync(root);
  }
  function placeMenu(root, menu){
    menu.style.top='';
    menu.style.bottom='';
    menu.style.margin='';
    menu.style.maxHeight='';
    var body=root.closest('.side-panel-body')||document.documentElement;
    var rootBox=root.getBoundingClientRect();
    var bodyBox=body.getBoundingClientRect();
    var below=bodyBox.bottom-rootBox.bottom;
    var above=rootBox.top-bodyBox.top;
    var cap=Math.min(288, window.innerHeight*0.5);
    if(below<180 && above>below){
      menu.style.top='auto';
      menu.style.bottom='100%';
      menu.style.margin='0 0 .25rem';
      menu.style.maxHeight=Math.max(140, Math.min(cap, above-8))+'px';
      return;
    }
    menu.style.maxHeight=Math.max(140, Math.min(cap, below-8))+'px';
  }
  function closeAll(except){
    document.querySelectorAll('[data-rich-select].is-open').forEach(function(el){
      if(el===except) return;
      el.classList.remove('is-open');
      var menu=el.querySelector('.rich-select-menu');
      if(menu){ menu.hidden=true; resetCreate(menu); }
      var btn=el.querySelector('.rich-select-trigger');
      if(btn) btn.setAttribute('aria-expanded','false');
    });
  }
  document.querySelectorAll('[data-rich-select]').forEach(function(root){
    var menu=root.querySelector('.rich-select-menu');
    var btn=root.querySelector('.rich-select-trigger');
    if(!menu||!btn) return;
    sync(root);
    btn.addEventListener('click', function(){
      var open=root.classList.contains('is-open');
      closeAll();
      if(open) return;
      root.classList.add('is-open');
      menu.hidden=false;
      btn.setAttribute('aria-expanded','true');
      placeMenu(root, menu);
    });
    menu.addEventListener('click', function(e){
      if(e.target.closest('.rich-select-create')) return;
      var opt=e.target.closest('[role=option]');
      if(!opt||!menu.contains(opt)) return;
      pick(root, menu, opt, false);
    });
    var toggle=menu.querySelector('.rich-select-create-toggle');
    var form=menu.querySelector('.rich-select-create-form');
    var input=menu.querySelector('.rich-select-create-input');
    if(toggle && form && input){
      function commitCreate(e){
        if(e){ e.preventDefault(); e.stopPropagation(); }
        var value=input.value.trim();
        if(!value || value.indexOf(',')!==-1) return;
        var list=menu.querySelector('ul[role=listbox]');
        if(!list) return;
        var empty=list.querySelector('.rich-select-empty');
        if(empty) empty.remove();
        var opt=optionFor(root, value);
        if(!opt){
          opt=makeCustom(value);
          list.appendChild(opt);
        }
        pick(root, menu, opt, true);
        resetCreate(menu);
      }
      toggle.addEventListener('click', function(e){
        e.preventDefault(); e.stopPropagation();
        toggle.hidden=true;
        form.hidden=false;
        input.focus();
      });
      var add=form.querySelector('button');
      if(add) add.addEventListener('click', commitCreate);
      input.addEventListener('keydown', function(e){
        if(e.key==='Enter') commitCreate(e);
      });
    }
  });
  document.addEventListener('mousedown', function(e){
    if(e.target.closest('[data-rich-select]')) return;
    closeAll();
  });
  document.addEventListener('keydown', function(e){
    if(e.key!=='Escape') return;
    var open=document.querySelector('[data-rich-select].is-open');
    var menu=open && open.querySelector('.rich-select-menu');
    var form=menu && menu.querySelector('.rich-select-create-form');
    if(form && !form.hidden){ resetCreate(menu); return; }
    closeAll();
  });
})();
