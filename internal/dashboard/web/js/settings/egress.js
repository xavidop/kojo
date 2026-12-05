// Egress & credentials: the outer limits of what any skill's kit may ask for.

import { h } from '../dom.js';
import { panel } from '../components/bits.js';
import { field, linesInput, listEditor } from '../components/form.js';

export const meta = {
  object: 'settings/egress',
  title: 'Egress & credentials',
  intro: 'Sandboxes reach nothing by default. A skill’s kit may allow hosts and name credentials, but only from the lists approved here.',
  scoped: true,
};

// The server's rule (config.ValidHostPattern): a hostname or *.domain, with
// an optional :port from 1 to 65535. A bare * would allow everything.
export function badHost(entry) {
  let host = entry;
  const colon = entry.lastIndexOf(':');
  if (colon >= 0) {
    const port = entry.slice(colon + 1);
    if (!/^[1-9][0-9]{0,4}$/.test(port) || Number(port) > 65535) return true;
    host = entry.slice(0, colon);
  }
  const rest = host.startsWith('*.') ? host.slice(2) : host;
  return rest === '' || /[*/:@[\]\s]/.test(rest) || rest.startsWith('.') || rest.endsWith('.');
}

export function form(content, { readOnly, changed }) {
  content.allowed_hosts = content.allowed_hosts || [];
  content.allowed_credentials = content.allowed_credentials || [];
  const warning = h('p', { class: 'field__error', role: 'alert', hidden: true });
  const check = () => {
    const bad = content.allowed_hosts.filter(badHost);
    warning.hidden = bad.length === 0;
    warning.textContent = bad.length ? `Not a hostname or a *.domain pattern, with an optional :port: ${bad.join(', ')}` : '';
  };

  const node = h('div', { class: 'formgrid' },
    panel('Hosts a sandbox may reach', { meta: `${content.allowed_hosts.length} approved` },
      field('Approved hosts', linesInput({
        value: content.allowed_hosts, rows: 12, readOnly, placeholder: 'proxy.golang.org',
        onChange: (v) => { content.allowed_hosts = v; check(); changed(); },
      }), { hint: 'One per line. *.example.com covers subdomains. An entry allows ports 443 and 80; write host:port for another. Each skill still lists the hosts it needs; this is the most any of them can list.' }),
      warning),
    panel('Credentials a skill may use', { meta: 'by name only' },
      listEditor('Approved credential names', content.allowed_credentials, {
        placeholder: 'github', disabled: readOnly, addLabel: 'Add credential name',
        onChange: (v) => { content.allowed_credentials = v; changed(); },
        hint: 'The name of a credential configured in the deployment (kojo.yaml, a Kubernetes Secret, Vault). The secret is never entered or shown here: the egress proxy injects it outside the sandbox.',
      })));
  return { node, value: () => ({ allowed_hosts: content.allowed_hosts, allowed_credentials: content.allowed_credentials }) };
}
