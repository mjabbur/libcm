package vm_test

import "testing"

func TestRegExpIndicesGCZeal(t *testing.T) {
	for _, zeal := range []uint32{1, 2} {
		runUnderGCZeal(t, zeal, `
    let m = /(?<first>a)(?<missing>b)?/d.exec('😀a');
    let i = m.indices;
    [i[0][0], i[0][1], i[1][0], i[1][1], i[2] === undefined,
     i.groups.first === i[1], i.groups.missing === undefined,
     Object.getPrototypeOf(i.groups) === null,
     /a/d.exec('a').indices.groups === undefined].join(',')
  `, "2,3,2,3,true,true,true,true,true")
	}
}

func TestDuplicateNamedGroupsIndicesGCZeal(t *testing.T) {
	for _, zeal := range []uint32{1, 2} {
		runUnderGCZeal(t, zeal, `
  let a = /(?<x>a)|(?<x>b)/d.exec('😀a');
  let b = /(?<x>a)|(?<x>b)/d.exec('😀b');
  let c = /(?:(?<x>a)|(?<x>b))?/d.exec('z');
  let cb = 'b'.replace(/(?<x>a)|(?<x>b)/, (...v) => v[v.length - 1].x);
  [a.groups.x, a.indices.groups.x === a.indices[1], a.indices.groups.x[0],
   b.groups.x, b.indices.groups.x === b.indices[2], b.indices.groups.x[1],
   c.groups.x === undefined, c.indices.groups.x === undefined,
   'b'.replace(/(?<x>a)|(?<x>b)/, '$<x>'), cb].join(',')
  `, "a,true,2,b,true,3,true,true,b,b")
	}
}

func TestReplacePrimitiveGroupsGCZeal(t *testing.T) {
	for _, zeal := range []uint32{1, 2} {
		runUnderGCZeal(t, zeal, `
   let r = /a/;
   r.exec = function(s) { let m = ['a']; m.index = 0; m.groups = 'xy'; return m; };
   let str = RegExp.prototype[Symbol.replace].call(r, 'a', '$<0>-$<1>');
   r.exec = function(s) { let m = ['a']; m.index = 0; m.groups = null; return m; };
   let thrown = false; try { RegExp.prototype[Symbol.replace].call(r, 'a', 'x'); } catch(e) { thrown = e instanceof TypeError; }
   [str, thrown].join(',')
  `, "x-y,true")
	}
}
