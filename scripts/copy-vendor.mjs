// Copies the front-end libraries to web/static/vendor and the Lucide icons in use to web/icons.
// Everything ends up inside the binary: LocalTube works without internet access.
import { copyFileSync, mkdirSync, readFileSync, writeFileSync } from 'node:fs';
import { dirname, join } from 'node:path';
import { fileURLToPath } from 'node:url';

const root = join(dirname(fileURLToPath(import.meta.url)), '..');
const nm = (...p) => join(root, 'node_modules', ...p);
const out = (...p) => join(root, 'web', ...p);

const copies = [
    [nm('alpinejs', 'dist', 'cdn.min.js'), out('static', 'vendor', 'alpine', 'alpine.min.js')],
    [nm('htmx.org', 'dist', 'htmx.min.js'), out('static', 'vendor', 'htmx', 'htmx.min.js')],
    [nm('tus-js-client', 'dist', 'tus.min.js'), out('static', 'vendor', 'tus', 'tus.min.js')],
    [nm('hls.js', 'dist', 'hls.light.min.js'), out('static', 'vendor', 'hls', 'hls.light.min.js')],
    [nm('plyr', 'dist', 'plyr.min.js'), out('static', 'vendor', 'plyr', 'plyr.min.js')],
    [nm('plyr', 'dist', 'plyr.css'), out('static', 'vendor', 'plyr', 'plyr.css')],
    [nm('plyr', 'dist', 'plyr.svg'), out('static', 'vendor', 'plyr', 'plyr.svg')],
];
for (const [from, to] of copies) {
    mkdirSync(dirname(to), { recursive: true });
    copyFileSync(from, to);
    console.log('copied', to.replace(root, '.'));
}

const icons = [
    'house', 'upload', 'search', 'menu', 'trash-2', 'pencil', 'download', 'sun', 'moon', 'play', 'x',
    'check', 'rotate-ccw', 'clock', 'circle-alert', 'film', 'sparkles', 'undo-2', 'hard-drive',
    'arrow-left', 'loader-circle', 'ellipsis-vertical', 'image', 'monitor-play', 'cloud-upload',
    'list-video', 'eye', 'calendar', 'chevron-down', 'chevron-up', 'trash', 'info', 'wifi-off', 'smartphone',
    'users', 'square-play', 'shield-user', 'circle-user-round', 'log-out', 'settings', 'key-round', 'user-plus',
    'camera', 'image-plus', 'thumbs-up', 'radio', 'mic', 'mic-off', 'switch-camera', 'circle-stop', 'lock', 'plus',
];
mkdirSync(out('icons'), { recursive: true });
for (const name of icons) {
    const svg = readFileSync(nm('lucide-static', 'icons', `${name}.svg`), 'utf8');
    // keep only the inner content (paths); the server builds the <svg>
    const inner = svg.replace(/<!--[\s\S]*?-->/g, '').replace(/^[\s\S]*?<svg[^>]*>/, '').replace(/<\/svg>[\s\S]*$/, '')
        .split('\n').map((l) => l.trim()).filter(Boolean).join('');
    writeFileSync(out('icons', `${name}.svg`), inner + '\n');
}
console.log(`${icons.length} icons in web/icons`);
