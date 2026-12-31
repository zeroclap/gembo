const T=(x,y,s,o={})=>`<text x="${x}" y="${y}" text-anchor="${o.a||'start'}" class="${o.c||''}" style="${o.s||''}">${s}</text>`;
const Ln=(x1,y1,x2,y2,c,w=1,d='')=>`<line x1="${x1}" y1="${y1}" x2="${x2}" y2="${y2}" stroke="${c}" stroke-width="${w}" stroke-dasharray="${d}"/>`;
const P=(d,c,w=2,dash='')=>`<path d="${d}" fill="none" stroke="${c}" stroke-width="${w}" stroke-dasharray="${dash}" stroke-linejoin="round"/>`;
