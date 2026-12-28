/**
 * Article sanitizing tests.
 *
 * These run the real GoReadApp.sanitizeContent with the DOMPurify build that
 * the frontend build copies to web/static/js/purify.min.js.
 */
const fs = require('fs');
const path = require('path');

const appSource = fs.readFileSync(path.join(__dirname, '../static/js/app.js'), 'utf8');
const DOMPurify = require('dompurify/dist/purify.min.js');
const GoReadApp = new Function('DOMPurify', `${appSource}\nreturn GoReadApp;`)(DOMPurify);

// render sanitizes html and parses the result the way the article pane does.
function render(html, stripImages) {
    const app = Object.create(GoReadApp.prototype);
    const container = document.createElement('div');
    container.innerHTML = app.sanitizeContent(html, stripImages);
    return container;
}

describe('sanitizeContent', () => {
    test('keeps ordinary article markup', () => {
        const html = '<h2>Title</h2><p>Some <strong>text</strong> and <a href="https://example.com/a">a link</a></p>'
            + '<img src="https://example.com/a.png" alt="A"><pre><code>x &lt; y</code></pre>';
        expect(render(html).innerHTML).toBe(html);
    });

    test('strips images only when asked', () => {
        const html = '<p>Text<img src="https://example.com/a.png"></p>';
        expect(render(html).querySelector('img')).not.toBeNull();
        expect(render(html, true).innerHTML).toBe('<p>Text</p>');
    });

    test.each([
        ['script', '<p>ok</p><script>alert(1)</script>'],
        ['iframe', '<p>ok</p><iframe src="https://example.com"></iframe>'],
        ['object', '<p>ok</p><object data="x.swf"></object>'],
        ['embed', '<p>ok</p><embed src="x.swf">'],
        ['event handler', '<p>ok</p><img src="x" onerror="alert(1)">'],
        ['less common event handler', '<p>ok</p><details open ontoggle="alert(1)">x</details>'],
        ['javascript: link', '<p>ok</p><a href="javascript:alert(1)">x</a>'],
        ['script in SVG', '<p>ok</p><svg><script>alert(1)</script></svg>'],
        ['handler hidden in raw text', '<p>ok</p><svg><style><img src=x onerror=alert(1)></style></svg>'],
        ['handler hidden in an attribute', '<p>ok</p><noscript><p title="</noscript><img src=x onerror=alert(1)>"></noscript>'],
    ])('removes %s', (_name, html) => {
        const container = render(html);
        expect(container.querySelector('p').textContent).toBe('ok');
        expect(container.querySelector('script, iframe, object, embed')).toBeNull();
        container.querySelectorAll('*').forEach((element) => {
            for (const { name, value } of element.attributes) {
                expect(name).not.toMatch(/^on/i);
                expect(value).not.toMatch(/^\s*javascript:/i);
            }
        });
    });
});

describe('page scripts', () => {
    const templateDir = path.join(__dirname, '../templates');

    // The Content Security Policy blocks scripts from any other host.
    test('templates load scripts only from this site', () => {
        const sources = fs.readdirSync(templateDir)
            .filter((name) => name.endsWith('.html'))
            .flatMap((name) => fs.readFileSync(path.join(templateDir, name), 'utf8').match(/<script[^>]*>/g) || []);

        expect(sources.length).toBeGreaterThan(0);
        sources.forEach((tag) => {
            expect(tag).toMatch(/src="(\{\{asset |\/static\/)/);
        });
    });

    test('index.html loads the site\'s copy of DOMPurify before app.js', () => {
        const html = fs.readFileSync(path.join(templateDir, 'index.html'), 'utf8');
        const purify = html.indexOf('<script src="{{asset "js/purify.min.js"}}"');
        expect(purify).toBeGreaterThan(-1);
        expect(purify).toBeLessThan(html.indexOf('<script src="{{asset "js/app.min.js"}}"'));
    });
});
