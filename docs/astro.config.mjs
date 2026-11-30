// @ts-check
import { defineSite } from '@platform-kit/docs/config';

// The theme, the link plugins and the page types come from the docs system of
// platform-kit-org/kit. site.yaml holds the values of this site. The landing page has
// a status panel, so the site has its own hero.
export default defineSite({
  overrides: { Hero: './src/components/overrides/Hero.astro' },
});
