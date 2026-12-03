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

// The server's rule: a hostname, or *.domain. A bare * would allow everything.
function badHost(hostname) {
  const rest = hostname.startsWith('*.') ? hostname.slice(2) : hostname;
  return rest === '' || /[*/:\s]/.test(rest) || (!rest.includes('.') && rest !== 'localhost');
}

export function form(content, { readOnly, changed }) {
  content.allowed_hosts = content.allowed_hosts || [];
  content.allowed_credentials = content.allowed_credentials || [];
  const warning = h('p', { class: 'field__error', role: 'alert', hidden: true });
  const check = () => {
    const bad = content.allowed_hosts.filter(badHost);
    warning.hidden = bad.length === 0;
    warning.textContent = bad.length ? `Not a hostname or a *.domain pattern: ${bad.join(', ')}` : '';
  };

  const node = h('div', { class: 'formgrid' },
    panel('Hosts a sandbox may reach', { meta: `${content.allowed_hosts.length} approved` },
      field('Approved hosts', linesInput({
        value: content.allowed_hosts, rows: 12, readOnly, placeholder: 'proxy.golang.org',
        onChange: (v) => { content.allowed_hosts = v; check(); changed(); },
      }), { hint: 'One per line. *.example.com covers subdomains. Each skill still lists the hosts it needs; this is the most any of them can list.' }),
      warning),
    panel('Credentials a skill may use', { meta: 'by name only' },
      listEditor('Approved credential names', content.allowed_credentials, {
        placeholder: 'github', disabled: readOnly, addLabel: 'Add credential name',
        onChange: (v) => { content.allowed_credentials = v; changed(); },
        hint: 'The name of a credential configured in the deployment (kojo.yaml, a Kubernetes Secret, Vault). The secret is never entered or shown here: the egress proxy injects it outside the sandbox.',
      })));
  return { node, value: () => ({ allowed_hosts: content.allowed_hosts, allowed_credentials: content.allowed_credentials }) };
}
