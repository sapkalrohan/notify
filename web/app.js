// Two small helpers: ask before risky buttons, and keep the QR code fresh.
document.addEventListener('submit', function (e) {
  var b = e.submitter, q = (b && b.dataset.confirm) || e.target.dataset.confirm;
  if (q && !confirm(q)) { e.preventDefault(); return; }
  if (b && !e.target.target) setTimeout(function () { b.disabled = true; }, 0);
});
(function poll() {
  var box = document.getElementById('wa');
  if (!box) return;
  setTimeout(function () {
    fetch('/setup/wa', { redirect: 'error' }).then(function (r) { return r.ok ? r.text() : null; }).then(function (t) {
      if (t && t !== box.innerHTML && !box.contains(document.activeElement)) box.innerHTML = t;
    }).catch(function () {}).finally(poll);
  }, 2500);
})();
(function () {
  var f = document.getElementById('pick'), out = document.getElementById('sum');
  if (!f) return;
  function add() {
    var n = 0, s = 0;
    f.querySelectorAll('input[name=t]:checked').forEach(function (b) { n++; s += +b.dataset.size; });
    out.textContent = n ? n + (n === 1 ? ' title, ' : ' titles, ') + (s / 1e9).toFixed(1) + ' GB' : 'Nothing ticked';
  }
  f.addEventListener('change', add);
  add();
})();
document.querySelectorAll('form[data-auto]').forEach(function (f) { // ticking something works it out again at once
  f.querySelector('.acts').hidden = true;
  f.addEventListener('change', function () { f.submit(); });
});
(function () { // the search box above a list: every word has to be in the name. What is ticked stays ticked, also while it is hidden
  var find = document.getElementById('find'), none = document.getElementById('none');
  if (!find) return;
  function plain(s) { return s.normalize('NFD').replace(/[\u0300-\u036f]/g, '').toLowerCase(); }
  function filter() {
    var words = plain(find.value).split(/\s+/).filter(Boolean), all = 0;
    document.querySelectorAll('[data-part]').forEach(function (part) {
      var n = 0;
      part.querySelectorAll('li').forEach(function (l) {
        var name = plain(l.querySelector('b').textContent);
        l.hidden = !words.every(function (w) { return name.indexOf(w) >= 0; });
        if (!l.hidden) n++;
      });
      part.hidden = !n;
      if (part.tagName === 'DETAILS') part.open = n > 0 && words.length > 0;
      all += n;
    });
    none.hidden = all > 0;
  }
  find.addEventListener('input', filter);
  window.addEventListener('pageshow', filter);
  find.parentNode.hidden = false;
})();
