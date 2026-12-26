// The e2e test runs this file before and after minifying and compares
// window.result. It uses the kinds of code the sites write: ES5 with Vue-style
// objects, and some ES2015.
(function () {
  'use strict';

  var counter = {
    count: 0,
    increase: function (step) {
      this.count = this.count + (step || 1);
      return this;
    }
  };

  function format(value, unit) {
    unit = unit === undefined ? 'KB' : unit;
    return value.toFixed(1) + ' ' + unit;
  }

  const sizes = [1024, 2048, 4096];
  let total = 0;
  for (const size of sizes) {
    total += size;
  }

  class Shortener {
    constructor(prefix = 'https://reurl.cc/') {
      this.prefix = prefix;
    }
    link(id) {
      return `${this.prefix}${id}`;
    }
  }

  const {count} = counter.increase().increase(3);
  const ids = ['a1', 'b2'].map((id) => new Shortener().link(id));
  const re = /^[a-z]+\/(\d+)$/;
  const match = 'item/42'.match(re);

  window.result = {
    count: count,
    total: format(total / 1024),
    ids: [...ids],
    matched: match[1],
    keys: Object.keys({b: 1, a: 2}).sort().join(','),
    longString: 'spaces    kept'
  };
})();
