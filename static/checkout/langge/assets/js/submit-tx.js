(function () {
    var m = location.pathname.match(/\/pay\/checkout\/([^\/]+)/);
    if (!m) return;
    var tradeId = decodeURIComponent(m[1]);

    function wire() {
        var btn = document.getElementById('submitTxBtn');
        var input = document.getElementById('submitTxInput');
        var msg = document.getElementById('submitTxMsg');
        if (!btn || !input || !msg) return;

        btn.addEventListener('click', function () {
            var hash = (input.value || '').trim();
            if (!hash) {
                msg.textContent = '请粘贴交易哈希';
                return;
            }
            btn.disabled = true;
            msg.textContent = '提交中…';
            fetch('/pay/submit-tx-hash/' + encodeURIComponent(tradeId), {
                method: 'POST',
                headers: { 'Content-Type': 'application/json' },
                body: JSON.stringify({ block_transaction_id: hash })
            }).then(function (r) { return r.json(); }).then(function (d) {
                if (d.status_code === 200) {
                    msg.textContent = '已提交，等待链上确认…';
                } else {
                    msg.textContent = d.message || '提交失败';
                    btn.disabled = false;
                }
            }).catch(function () {
                msg.textContent = '网络错误，请重试';
                btn.disabled = false;
            });
        });
    }

    if (document.readyState === 'loading') {
        document.addEventListener('DOMContentLoaded', wire);
    } else {
        wire();
    }
})();
