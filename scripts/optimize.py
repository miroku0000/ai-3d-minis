"""Blender 4.2+ adapter invoked by the Go CLI; coordinates/output are mm.

Thin-wall checks sample inward face-normal rays, not a certified thickness proof.
"""
import argparse
import json
import math
from pathlib import Path
import sys

import bpy
import bmesh
from mathutils import Vector
from mathutils.bvhtree import BVHTree


def activate(obj):
    bpy.ops.object.select_all(action='DESELECT')
    obj.select_set(True)
    bpy.context.view_layer.objects.active = obj


def triangles(obj):
    obj.data.calc_loop_triangles()
    return len(obj.data.loop_triangles)


def topology(obj, repair=False):
    bm = bmesh.new()
    bm.from_mesh(obj.data)
    shells = 0
    if repair:
        bmesh.ops.remove_doubles(bm, verts=list(bm.verts), dist=0.00001)
        loose = [v for v in bm.verts if not v.link_faces]
        bmesh.ops.delete(bm, geom=loose, context='VERTS')
        boundary = [e for e in bm.edges if e.is_boundary]
        if boundary:
            bmesh.ops.holes_fill(bm, edges=boundary, sides=0)
        bmesh.ops.recalc_face_normals(bm, faces=list(bm.faces))
        # Correct inward orientation independently for every connected shell.
        remaining = set(bm.faces)
        while remaining:
            shells += 1
            shell, stack = [], [remaining.pop()]
            while stack:
                face = stack.pop()
                shell.append(face)
                for edge in face.edges:
                    for neighbor in edge.link_faces:
                        if neighbor in remaining:
                            remaining.remove(neighbor)
                            stack.append(neighbor)
            volume = 0.0
            for face in shell:
                origin = face.verts[0].co
                for i in range(1, len(face.verts)-1):
                    volume += origin.dot(face.verts[i].co.cross(face.verts[i+1].co))/6
            if volume < 0:
                bmesh.ops.reverse_faces(bm, faces=shell)
        bm.normal_update()
        bm.to_mesh(obj.data)
        obj.data.update()
    bad_edges = sum(not e.is_manifold or not e.is_contiguous for e in bm.edges)
    bad_vertices = sum(not v.is_manifold for v in bm.verts)
    result = {'watertight': bool(bm.faces) and bad_edges == 0 and bad_vertices == 0,
              'non_manifold_edges': bad_edges, 'non_manifold_vertices': bad_vertices,
              'connected_shells': shells if repair else None}
    bm.free()
    return result


def bounds(obj):
    points = [v.co for v in obj.data.vertices]
    if not points:
        raise RuntimeError('Input has no mesh vertices')
    return Vector(tuple(min(p[i] for p in points) for i in range(3))), Vector(tuple(max(p[i] for p in points) for i in range(3)))


def thin_walls(obj):
    bm = bmesh.new()
    bm.from_mesh(obj.data)
    bm.normal_update()
    bm.faces.ensure_lookup_table()
    tree = BVHTree.FromBMesh(bm)
    regions, missed, thin_count = {}, 0, 0
    epsilon = 0.0001
    for face in bm.faces:
        center, normal = face.calc_center_median(), face.normal
        if normal.length < 0.5:
            missed += 1
            continue
        hit, hit_normal, index, distance = tree.ray_cast(center-normal*epsilon, -normal)
        if hit is None or hit_normal.dot(normal) >= 0:
            missed += 1
            continue
        thickness = distance+epsilon
        if thickness < 0.8:
            thin_count += 1
            cell = tuple(math.floor(v/0.8) for v in center)
            if cell not in regions:
                regions[cell] = {'cell_min_mm': [i*0.8 for i in cell],
                                 'cell_max_mm': [(i+1)*0.8 for i in cell],
                                 'position_mm': list(center), 'minimum_thickness_mm': thickness,
                                 'sample_count': 0}
            region = regions[cell]
            region['sample_count'] += 1
            if thickness < region['minimum_thickness_mm']:
                region['minimum_thickness_mm'] = thickness
                region['position_mm'] = list(center)
    bm.free()
    return {'threshold_mm': 0.8, 'method': 'inward face-center normal ray samples',
            'limitation': 'Approximate surface samples; can miss oblique or unsampled fragile regions. Inspect in slicer.',
            'unresolved_samples': missed, 'thin_spot_count': thin_count, 'region_count': len(regions),
            'region_grid_mm': 0.8, 'regions': list(regions.values())}


def main(a, report):
    bpy.ops.object.select_all(action='SELECT')
    bpy.ops.object.delete(use_global=False)
    suffix = Path(a.input).suffix.lower()
    if suffix == '.glb':
        bpy.ops.import_scene.gltf(filepath=a.input)
    elif suffix == '.obj':
        bpy.ops.wm.obj_import(filepath=a.input, forward_axis='Y', up_axis='Z')
    else:
        bpy.ops.wm.stl_import(filepath=a.input, forward_axis='Y', up_axis='Z')
    objects = [o for o in bpy.context.scene.objects if o.type == 'MESH']
    if not objects:
        raise RuntimeError('Input contains no mesh objects')
    bpy.ops.object.select_all(action='DESELECT')
    for obj in objects:
        obj.select_set(True)
    bpy.context.view_layer.objects.active = objects[0]
    bpy.ops.object.convert(target='MESH')
    bpy.ops.object.join()
    obj = bpy.context.object
    # Bake all imported world transforms into vertices, then use numeric mm.
    obj.data.transform(obj.matrix_world)
    obj.matrix_world.identity()
    report['triangles_before'] = triangles(obj)
    lo, hi = bounds(obj)
    raw_height = hi.z-lo.z
    if raw_height <= 0:
        raise RuntimeError('Mesh must have positive Z height; orient upright first')
    # Voxel pitch is expressed in intended final mm without scaling before remesh.
    obj.data.remesh_voxel_size = a.voxel_size*raw_height/a.height
    obj.data.remesh_voxel_adaptivity = 0
    activate(obj)
    bpy.ops.object.voxel_remesh()
    report['stages'].append('voxel remesh')
    report['after_repair'] = topology(obj, repair=True)
    report['stages'].append('repair loose geometry, weld, fill boundaries, recalculate normals, verify')
    if not report['after_repair']['watertight']:
        raise RuntimeError('Mesh remains non-manifold after repair; no STL exported')
    lo, hi = bounds(obj)
    scale = a.height/(hi.z-lo.z)
    center = Vector(((lo.x+hi.x)/2, (lo.y+hi.y)/2, lo.z))
    for vertex in obj.data.vertices:
        vertex.co = (vertex.co-center)*scale
    report['stages'].append('scale character to target height')
    if not a.no_base:
        # 2 mm base; embed character 0.2 mm for a volumetric union.
        for vertex in obj.data.vertices:
            vertex.co.z += 1.8
        bpy.ops.mesh.primitive_cylinder_add(vertices=128, radius=a.base_diameter/2, depth=2, location=(0, 0, 1))
        base = bpy.context.object
        activate(obj)
        union = obj.modifiers.new('Fuse round base', 'BOOLEAN')
        union.operation = 'UNION'
        union.solver = 'EXACT'
        union.object = base
        bpy.ops.object.modifier_apply(modifier=union.name)
        bpy.data.objects.remove(base, do_unlink=True)
        report['stages'].append('exact boolean union with 2 mm round base, 0.2 mm overlap')
    report['final_topology'] = topology(obj, repair=True)
    if not a.no_base and report['final_topology']['connected_shells'] > report['after_repair']['connected_shells']:
        raise RuntimeError('Base does not intersect the character; increase base diameter or adjust mesh placement')
    report['watertight'] = report['final_topology']['watertight']
    if not report['watertight']:
        raise RuntimeError('Final mesh is not watertight; no STL exported')
    activate(obj)
    modifier = obj.modifiers.new('STL triangles', 'TRIANGULATE')
    bpy.ops.object.modifier_apply(modifier=modifier.name)
    report['thin_walls'] = thin_walls(obj)
    report['stages'].append('thin-wall report below 0.8 mm')
    report['triangles_after'] = triangles(obj)
    lo, hi = bounds(obj)
    report['final_dimensions_mm'] = list(hi-lo)
    bpy.ops.wm.stl_export(filepath=a.output, export_selected_objects=True,
                          apply_modifiers=True, forward_axis='Y', up_axis='Z')
    report['status'] = 'complete'


if __name__ == '__main__':
    parser = argparse.ArgumentParser()
    for flag in ['input', 'output', 'report']:
        parser.add_argument('--'+flag, required=True)
    parser.add_argument('--voxel-size', type=float, default=0.12)
    parser.add_argument('--height', type=float, default=32)
    parser.add_argument('--base-diameter', type=float, default=25)
    parser.add_argument('--no-base', action='store_true')
    args = parser.parse_args(sys.argv[sys.argv.index('--')+1:])
    report = {'status': 'failed', 'input': args.input, 'output': args.output,
              'settings': vars(args), 'stages': [], 'blender_version': bpy.app.version_string,
              'orientation': 'Z-up; source height normalized to target mm',
              'watertight_definition': 'closed consistently oriented edge/vertex manifold; not an intersection proof'}
    try:
        main(args, report)
    except Exception as error:
        report['error'] = str(error)
        raise
    finally:
        Path(args.report).write_text(json.dumps(report, indent=2)+'\n', encoding='utf-8')
